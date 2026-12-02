// Command uploadbench measures file upload throughput over an emulated
// network.
//
// It starts an in-process tgtest cluster and connects clients to it through
// links with a round-trip delay and a bandwidth limit per connection, then
// uploads a file with the given uploader settings and reports the speed.
// Each connection is a separate client, and parts are spread over them in
// turn.
//
// The upload speed is about min(bytes in flight / RTT, connections × limit
// per connection). On 2026-12-01 Telegram took about 8.5 MiB/s over one
// connection, and 12-14 MiB/s over 16, without flood waits.
package main

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-faster/errors"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/tgtest/cluster"
	"github.com/gotd/td/transport"
)

const homeDC = 2

// link emulates one direction of a network path: data is serialized at
// rate bytes per second and delivered delay later.
type link struct {
	delay time.Duration
	rate  float64 // bytes per second, 0 is unlimited
	in    chan chunk
	free  time.Time // when the link finishes serializing queued data
}

type chunk struct {
	data []byte
	at   time.Time
}

func newLink(delay time.Duration, rate float64) *link {
	return &link{delay: delay, rate: rate, in: make(chan chunk, 1<<16)}
}

// send queues data; called from one goroutine.
func (l *link) send(data []byte) {
	now := time.Now()
	start := now
	if l.free.After(start) {
		start = l.free
	}
	end := start
	if l.rate > 0 {
		end = start.Add(time.Duration(float64(len(data)) / l.rate * float64(time.Second)))
	}
	l.free = end
	l.in <- chunk{data: data, at: end.Add(l.delay)}
}

// deliver writes queued data to w when it arrives.
func (l *link) deliver(w net.Conn) {
	for c := range l.in {
		if d := time.Until(c.at); d > 0 {
			time.Sleep(d)
		}
		if _, err := w.Write(c.data); err != nil {
			_ = w.Close()
			return
		}
	}
}

// pump reads from r and sends to l.
func pump(r net.Conn, l *link) {
	defer close(l.in)
	for {
		buf := make([]byte, 64*1024)
		n, err := r.Read(buf)
		if n > 0 {
			l.send(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// emulate returns a connection to real through the emulated network.
func emulate(real net.Conn, rtt time.Duration, rate float64) net.Conn {
	client, mid := net.Pipe()
	up := newLink(rtt/2, rate)
	down := newLink(rtt/2, rate)
	go pump(mid, up)
	go up.deliver(real)
	go pump(real, down)
	go down.deliver(mid)
	return client
}

type config struct {
	name     string
	threads  int
	partSize int // 0 is auto
	conns    int // clients, each with its own connection
}

func parseConfig(s string) (config, error) {
	// threads/partKiB/conns, e.g. 16/512/4; threads and partKiB 0 are the
	// uploader defaults.
	f := strings.Split(s, "/")
	if len(f) != 3 {
		return config{}, errors.Errorf("bad config %q", s)
	}
	var v [3]int
	for i := range f {
		n, err := strconv.Atoi(f[i])
		if err != nil {
			return config{}, errors.Wrapf(err, "config %q", s)
		}
		v[i] = n
	}
	return config{name: s, threads: v[0], partSize: v[1] * 1024, conns: v[2]}, nil
}

// roundRobin spreads requests over invokers.
type roundRobin struct {
	n   atomic.Uint64
	all []tg.Invoker
}

func (r *roundRobin) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	i := r.n.Add(1) % uint64(len(r.all))
	return r.all[i].Invoke(ctx, input, output)
}

func main() {
	var (
		rtt     = flag.Duration("rtt", 100*time.Millisecond, "round-trip time")
		rateMiB = flag.Float64("rate", 8, "bandwidth per connection and direction, MiB/s (0 is unlimited)")
		sizeMiB = flag.Int("size", 32, "file size, MiB")
		configs = flag.String("c", "1/128/1,0/0/1,0/0/4", "comma-separated threads/partKiB/conns, 0 is the default")
	)
	flag.Parse()
	if err := run(*rtt, *rateMiB*1024*1024, *sizeMiB*1024*1024, *configs); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(rtt time.Duration, rate float64, size int, configs string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := cluster.NewCluster(cluster.Options{Protocol: transport.Intermediate})
	var received atomic.Int64
	ok := func(server *tgtest.Server, req *tgtest.Request) error {
		received.Add(int64(len(req.Buf.Buf)))
		return server.SendBool(req, true)
	}
	c.Dispatch(homeDC, "home").
		HandleFunc(tg.UploadSaveFilePartRequestTypeID, ok).
		HandleFunc(tg.UploadSaveBigFilePartRequestTypeID, ok)
	go func() { _ = c.Up(ctx) }()
	<-c.Ready()

	data := make([]byte, size)
	_, _ = rand.Read(data)

	fmt.Printf("rtt %s, %.0f MiB/s per connection, file %d MiB\n\n", rtt, rate/1024/1024, size/1024/1024)
	fmt.Printf("%-17s %8s %10s\n", "threads/KiB/conns", "time", "MiB/s")
	for s := range strings.SplitSeq(configs, ",") {
		cfg, err := parseConfig(s)
		if err != nil {
			return err
		}
		d, err := measure(ctx, c, cfg, rtt, rate, data)
		if err != nil {
			return errors.Wrap(err, cfg.name)
		}
		fmt.Printf("%-17s %8s %10.2f\n", cfg.name, d.Round(10*time.Millisecond),
			float64(len(data))/1024/1024/d.Seconds())
	}
	return nil
}

func measure(ctx context.Context, c *cluster.Cluster, cfg config, rtt time.Duration, rate float64, data []byte) (time.Duration, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		conn, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return emulate(conn, rtt, rate), nil
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		invokers []tg.Invoker
		errs     = make(chan error, cfg.conns)
		ready    = make(chan struct{}, cfg.conns)
	)
	for i := 0; i < cfg.conns; i++ {
		client := telegram.NewClient(1, "hash", telegram.Options{
			PublicKeys: c.Keys(),
			Resolver:   dcs.Plain(dcs.PlainOptions{Protocol: transport.Intermediate, Dial: dial}),
			DCList:     c.List(),
			NoUpdates:  true,
		})
		wg.Go(func() {
			errs <- client.Run(ctx, func(ctx context.Context) error {
				mu.Lock()
				invokers = append(invokers, client)
				mu.Unlock()
				ready <- struct{}{}
				<-ctx.Done()
				return nil
			})
		})
	}
	for i := 0; i < cfg.conns; i++ {
		select {
		case <-ready:
		case err := <-errs:
			return 0, errors.Wrap(err, "client")
		}
	}
	defer wg.Wait()
	defer cancel()

	u := uploader.NewUploader(tg.NewClient(&roundRobin{all: invokers}))
	if cfg.threads > 0 {
		u = u.WithThreads(cfg.threads)
	}
	if cfg.partSize > 0 {
		u = u.WithPartSize(cfg.partSize)
	}
	start := time.Now()
	if _, err := u.FromBytes(ctx, "file", data); err != nil {
		return 0, errors.Wrap(err, "upload")
	}
	return time.Since(start), nil
}
