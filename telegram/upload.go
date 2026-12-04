package telegram

import (
	"context"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
)

const defaultUploadPoolSize = 8

// Uploader returns a file uploader that sends parts through a pool of
// Options.UploadPoolSize connections to the home DC, one part per
// connection at a time, as the upload sessions of Telegram Desktop.
//
// The pool connects to the media-only addresses of the home DC where the
// config lists some (unless Options.FileDCRegularOnly), as FileDC does:
// uploads through the regular addresses stop at about 42 MiB/s, through
// the media-only ones they reached 51 MiB/s with 8 connections and 55 with
// 16.
//
// An uploader over Client.API() sends everything over the primary
// connection, where Telegram may close the connection with transport error
// -429 (transport flood) once a few MiB are in flight; so it keeps 1 MiB in
// flight by default, and this one Options.UploadPoolSize parts.
//
// The pool is created on first use, wrapped with Options.Middlewares, uses
// the primary session and is closed when Run returns. Must be used while
// the client is running.
func (c *Client) Uploader() *uploader.Uploader {
	if c.uploadPools == nil {
		// Client is not created by NewClient.
		return uploader.NewUploader(c.API())
	}
	inv := chainMiddlewares(uploadInvoker{client: c}, c.mw...)
	return uploader.NewUploader(tg.NewClient(inv)).WithThreads(int(c.uploadPoolSize))
}

// uploadInvoker invokes requests on the upload pool of the home DC.
type uploadInvoker struct {
	client *Client
}

func (u uploadInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	c := u.client
	return c.invokeCachedDC(ctx, c.uploadPools, c.session.Load().DC, input, output)
}
