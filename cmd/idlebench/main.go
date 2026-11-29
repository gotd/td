//go:build linux

// Command idlebench measures the memory and CPU overhead of idle clients.
//
// It starts an in-process tgtest cluster in a child process, connects -n
// telegram.Client instances to it over loopback TCP, leaves them idle for
// -idle and reports the cost per client (Linux only: it reads /proc and
// getrusage). Only the client side is measured:
// the server runs in its own process. PFS is not covered, as tgtest does
// not implement auth.bindTempAuthKey.
//
//	go run ./cmd/idlebench -n 1000 -idle 90s
package main

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-faster/errors"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/exchange"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgtest/cluster"
	"github.com/gotd/td/transport"
)

const homeDC = 2

// serverInfo is sent by the server process to the client process.
type serverInfo struct {
	Keys []string      `json:"keys"` // PEM-encoded PKCS1 public keys
	DCs  []tg.DCOption `json:"dcs"`
}

func runServer(ctx context.Context) error {
	c := cluster.NewCluster(cluster.Options{Protocol: transport.Intermediate})
	c.Dispatch(homeDC, "home")

	errc := make(chan error, 1)
	go func() { errc <- c.Up(ctx) }()
	select {
	case <-c.Ready():
	case err := <-errc:
		return errors.Wrap(err, "up")
	}

	info := serverInfo{DCs: c.List().Options}
	for _, k := range c.Keys() {
		info.Keys = append(info.Keys, string(pem.EncodeToMemory(&pem.Block{
			Type:  "RSA PUBLIC KEY",
			Bytes: x509.MarshalPKCS1PublicKey(k.RSA),
		})))
	}
	if err := json.NewEncoder(os.Stdout).Encode(info); err != nil {
		return errors.Wrap(err, "write info")
	}

	// The client process closes stdin when it is done.
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		errc <- nil
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		return nil
	}
}

func startServer(ctx context.Context) (*exec.Cmd, io.Closer, serverInfo, error) {
	cmd := exec.CommandContext(ctx, os.Args[0], "-server")
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, serverInfo{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, serverInfo{}, err
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, serverInfo{}, errors.Wrap(err, "start server")
	}
	var info serverInfo
	if err := json.NewDecoder(bufio.NewReader(stdout)).Decode(&info); err != nil {
		_ = cmd.Process.Kill()
		return nil, nil, serverInfo{}, errors.Wrap(err, "read server info")
	}
	return cmd, stdin, info, nil
}

type sample struct {
	heap, stack, sys uint64
	goroutines       int
	rss              uint64 // bytes, 0 if unknown
}

func measure() sample {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return sample{
		heap:       ms.HeapInuse,
		stack:      ms.StackInuse,
		sys:        ms.Sys,
		goroutines: runtime.NumGoroutine(),
		rss:        rss(os.Getpid()),
	}
}

// rss returns the resident set size of the process from /proc, or 0.
func rss(pid int) uint64 {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			kb, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(v), " kB"), 10, 64)
			if err != nil {
				return 0
			}
			return kb * 1024
		}
	}
	return 0
}

func cpuTime() time.Duration {
	var r syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &r); err != nil {
		return 0
	}
	return time.Duration(r.Utime.Nano() + r.Stime.Nano())
}

func run(ctx context.Context, n, parallel int, idle time.Duration) error {
	server, stop, info, err := startServer(ctx)
	if err != nil {
		return err
	}
	defer func() {
		_ = stop.Close()
		_ = server.Wait()
	}()

	var keys []exchange.PublicKey
	for _, k := range info.Keys {
		parsed, err := crypto.ParseRSAPublicKeys([]byte(k))
		if err != nil {
			return errors.Wrap(err, "parse key")
		}
		for _, p := range parsed {
			keys = append(keys, exchange.PublicKey{RSA: p})
		}
	}

	clientsCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	base := measure()
	start := time.Now()
	var (
		ready  sync.WaitGroup
		failed sync.Map
		wg     sync.WaitGroup
	)
	sem := make(chan struct{}, parallel)
	for i := 0; i < n; i++ {
		ready.Add(1)
		sem <- struct{}{}
		client := telegram.NewClient(1, "hash", telegram.Options{
			PublicKeys: keys,
			Resolver:   dcs.Plain(dcs.PlainOptions{Protocol: transport.Intermediate}),
			DCList:     dcs.List{Options: info.DCs},
		})
		wg.Add(1)
		go func() {
			defer wg.Done()
			var once sync.Once
			done := func() { once.Do(func() { <-sem; ready.Done() }) }
			err := client.Run(clientsCtx, func(ctx context.Context) error {
				done()
				<-ctx.Done()
				return nil
			})
			if err != nil && clientsCtx.Err() == nil {
				failed.Store(i, err)
			}
			done()
		}()
	}
	ready.Wait()
	connected := time.Since(start)
	var errs int
	failed.Range(func(k, v any) bool {
		if errs == 0 {
			fmt.Fprintln(os.Stderr, "client failed:", v)
		}
		errs++
		return true
	})
	if errs > 0 {
		return errors.Errorf("%d clients failed", errs)
	}

	cpu0 := cpuTime()
	time.Sleep(idle)
	cpu := cpuTime() - cpu0
	s := measure()

	perClient := func(after, before uint64) string {
		return fmt.Sprintf("%.1f KiB", float64(after-before)/1024/float64(n))
	}
	fmt.Printf("clients:         %d, connected in %s\n", n, connected.Round(time.Millisecond))
	fmt.Printf("heap in use:     %s per client\n", perClient(s.heap, base.heap))
	fmt.Printf("stacks in use:   %s per client\n", perClient(s.stack, base.stack))
	fmt.Printf("goroutines:      %.1f per client\n", float64(s.goroutines-base.goroutines)/float64(n))
	fmt.Printf("sys (from OS):   %s per client\n", perClient(s.sys, base.sys))
	if s.rss > 0 {
		fmt.Printf("RSS:             %s per client (process %.1f MiB)\n", perClient(s.rss, base.rss), float64(s.rss)/(1<<20))
	}
	fmt.Printf("idle CPU:        %.2f%% of one core for all clients over %s\n",
		100*cpu.Seconds()/idle.Seconds(), idle)
	return nil
}

func main() {
	var (
		serverMode = flag.Bool("server", false, "run the test server (internal)")
		n          = flag.Int("n", 1000, "number of clients")
		parallel   = flag.Int("parallel", 32, "clients connecting at once")
		idle       = flag.Duration("idle", time.Minute, "idle time before measuring")
	)
	flag.Parse()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	var err error
	if *serverMode {
		err = runServer(ctx)
	} else {
		err = run(ctx, *n, *parallel, *idle)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %+v\n", err)
		os.Exit(1)
	}
}
