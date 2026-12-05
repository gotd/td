// Package testing shows how to test code built on gotd without a network
// or a Telegram account: each test is a recipe to copy.
//
//   - bot_test.go: a bot's update handler, fed updates and checked by the
//     requests it sends (tgmock);
//   - signin_test.go: a sign-in through auth.Session, every server answer
//     scripted, e.g. an email code and 2FA;
//   - gap_test.go: messages of a channel gap recovered by gaprecovery;
//   - download_test.go: a download through the downloader, parts served by
//     a fake upload.getFile, with a flood wait in the middle.
//
// The pattern is the same everywhere: the code under test gets a
// *tg.Client over a tgmock.Invoker (or tgmock.Mock), a function that
// receives every request and returns the answer, so the test both scripts
// the server and checks what was sent.
package testing
