package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// covers reports whether a server has indexed heights 1 to last without a gap.
// event_search describes its coverage the same way on both servers.
func covers(c *Client, last int64) bool {
	reply, err := c.Post("event_search", map[string]any{"filter": map[string]any{}, "limit": "1"})
	if err != nil || reply.isError() {
		return false
	}
	ranges, _ := reply.result("coverage").([]any)
	if len(ranges) != 1 {
		return false
	}
	only, _ := ranges[0].(map[string]any)
	return fmt.Sprint(only["min_height"]) == "1" && fmt.Sprint(only["max_height"]) == fmt.Sprint(last)
}

// candidate is the server under test. It can be killed and started again.
type candidate struct {
	command []string
	process *exec.Cmd
	exited  chan error
}

func (c *candidate) start() error {
	c.process = exec.Command(c.command[0], c.command[1:]...)
	c.process.Stdout, c.process.Stderr = os.Stderr, os.Stderr
	if err := c.process.Start(); err != nil {
		return err
	}
	c.exited = make(chan error, 1)
	go func(process *exec.Cmd, exited chan error) { exited <- process.Wait() }(c.process, c.exited)
	return nil
}

func (c *candidate) kill() {
	_ = c.process.Process.Kill()
	<-c.exited
}

// check serves a generated chain, runs the candidate against it and compares
// the two once the candidate has indexed every block. Some blocks arrive while
// the candidate runs, and it is killed without warning along the way.
func check(args []string) (err error) {
	flags := flag.NewFlagSet("check", flag.ExitOnError)
	chain, blocks := chainFlags(flags)
	listen := flags.String("listen", "127.0.0.1:26957", "address of the reference server")
	address := flags.String("url", "http://127.0.0.1:26659", "address the candidate serves")
	live := flags.Int64("live", 50, "blocks committed while the candidate runs")
	interval := flags.Duration("interval", 100*time.Millisecond, "time between live blocks")
	kills := flags.Int("kills", 3, "times to kill and restart the candidate while live blocks arrive")
	wait := flags.Duration("wait", time.Minute, "time allowed for the candidate to finish indexing")
	calls := flags.Int("n", 700, "requests for each seed")
	seeds := flags.Int("seeds", 4, "query seeds, compared at the same time")
	_ = flags.Parse(args)
	if flags.NArg() == 0 || *live < 0 || *live >= *blocks {
		return errors.New("usage: searchbench check [flags] -- CANDIDATE [ARGS], with live below blocks")
	}

	node, err := openFilled(*chain, "", "", *blocks-*live)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, node.Close()) }()
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	served := make(chan error, 1)
	go func() { served <- node.Serve(ctx, listener, 0) }()

	server := &candidate{command: flags.Args()}
	if err := server.start(); err != nil {
		return err
	}
	defer func() { server.kill() }()

	// Spread the kills evenly over the live blocks.
	for i := int64(1); i <= *live; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-served:
			return fmt.Errorf("reference server: %w", err)
		case err := <-server.exited:
			server.exited <- err // kill reads it again
			return fmt.Errorf("candidate stopped by itself: %v", err)
		case <-time.After(*interval):
		}
		if err := node.Commit(); err != nil {
			return err
		}
		if k := int64(*kills); i*(k+1) / *live != (i-1)*(k+1) / *live && i < *live {
			server.kill()
			if err := server.start(); err != nil {
				return err
			}
		}
	}

	reference, tested := NewClient("http://"+listener.Addr().String()), NewClient(*address)
	deadline, start := time.Now().Add(*wait), time.Now()
	for !covers(tested, *blocks) {
		if time.Now().After(deadline) {
			return fmt.Errorf("candidate did not cover heights 1 to %d within %s", *blocks, *wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-server.exited:
			server.exited <- err
			return fmt.Errorf("candidate stopped by itself: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	fmt.Printf("candidate covers %d blocks after %d kills, %s after the last block\n", *blocks, *kills, time.Since(start).Round(time.Millisecond))
	return compareSeeds(reference, tested, *chain, *blocks, *calls, *seeds)
}
