package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
)

// coverage returns the height ranges a server has indexed, and nil if it does
// not answer. event_search describes them the same way on both servers.
func coverage(c *Client) [][2]int64 {
	reply, err := c.Post("event_search", map[string]any{"filter": map[string]any{}, "limit": "1"})
	if err != nil || reply.isError() {
		return nil
	}
	list, _ := reply.result("coverage").([]any)
	var ranges [][2]int64
	for _, entry := range list {
		fields, _ := entry.(map[string]any)
		var r [2]int64
		if _, err := fmt.Sscan(fmt.Sprint(fields["min_height"], " ", fields["max_height"]), &r[0], &r[1]); err != nil {
			return nil
		}
		ranges = append(ranges, r)
	}
	return ranges
}

// covers reports whether a server has indexed heights 1 to last without a gap.
func covers(c *Client, last int64) bool {
	return slices.Equal(coverage(c), [][2]int64{{1, last}})
}

func highest(c *Client) int64 {
	ranges := coverage(c)
	if len(ranges) == 0 {
		return 0
	}
	return ranges[len(ranges)-1][1]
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

// stopped returns why the candidate ended by itself, or nil if it still runs.
func (c *candidate) stopped() error {
	select {
	case err := <-c.exited:
		c.exited <- err // kill reads it again
		return fmt.Errorf("candidate stopped by itself: %v", err)
	default:
		return nil
	}
}

func (c *candidate) kill() {
	_ = c.process.Process.Kill()
	<-c.exited
}

// checker runs a candidate against a node that keeps committing blocks.
type checker struct {
	ctx               context.Context
	node              *Node
	link              *flakyListener
	served            chan error
	server            *candidate
	reference, tested *Client
	random            *rand.Rand
	interval, wait    time.Duration
	blocks            int64 // the node stops committing here
	disk              string
	wrong             chan error // first wrong answer while running
}

// step lets one interval pass and commits a block unless all are committed.
func (c *checker) step() error {
	select {
	case <-c.ctx.Done():
		return c.ctx.Err()
	case err := <-c.served:
		return fmt.Errorf("reference server: %w", err)
	case err := <-c.wrong:
		return err
	case <-time.After(c.interval):
	}
	if c.node.Indexed() < c.blocks {
		return c.node.Commit()
	}
	return nil
}

// until steps until done returns true.
func (c *checker) until(what string, done func() bool) error {
	for deadline := time.Now().Add(c.wait); !done(); {
		if err := c.server.stopped(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("candidate did not %s within %s, it covers %v", what, c.wait, coverage(c.tested))
		}
		if err := c.step(); err != nil {
			return err
		}
	}
	return nil
}

func (c *checker) restart() error {
	c.server.kill()
	return c.server.start()
}

// fault names what can go wrong, in the form -faults takes.
var faults = map[string]func(*checker) error{
	"kill":   (*checker).restart,
	"node":   (*checker).nodeRestarts,
	"repeat": (*checker).nodeRepeats,
	"disk":   (*checker).diskFills,
	"quiet":  nil, // comes after all others, see check
}

func (c *checker) nodeRestarts() error {
	c.link.down()
	time.Sleep(time.Second)
	return c.link.up()
}

// nodeRepeats sends subscribers the newest block again and then older ones.
func (c *checker) nodeRepeats() error {
	newest := c.node.blocks.Height()
	for _, height := range []int64{newest, newest, newest - 1, newest - 5, 1} {
		if err := c.node.Publish(max(1, height)); err != nil {
			return err
		}
	}
	return nil
}

// diskFills leaves the candidate no space for twenty blocks. It may stop with
// an error, and is then started again as a supervisor would.
func (c *checker) diskFills() error {
	before, exits := c.node.Indexed(), 0
	ballast, err := fillDisk(c.disk)
	if err != nil {
		return err
	}
	defer os.Remove(ballast)
	for range 20 {
		if err := c.step(); err != nil {
			return err
		}
		if c.server.stopped() != nil {
			exits++
			if err := c.restart(); err != nil {
				return err
			}
		}
	}
	reached := highest(c.tested)
	if err := os.Remove(ballast); err != nil {
		return err
	}
	fmt.Printf("disk full: candidate stopped %d times\n", exits)
	if exits == 0 && reached > before+1 {
		return fmt.Errorf("the full disk had no effect, use a smaller one: candidate went from %d to %d", before, reached)
	}
	// The last start may have failed for lack of space and not ended yet.
	time.Sleep(time.Second)
	if c.server.stopped() != nil {
		return c.restart()
	}
	return nil
}

// check serves a generated chain, runs the candidate against it and compares
// the two once the candidate has indexed every block. Some blocks arrive while
// the candidate runs, and the named faults happen along the way.
func check(args []string) (err error) {
	flags := flag.NewFlagSet("check", flag.ExitOnError)
	chain, blocks := chainFlags(flags)
	listen := flags.String("listen", "127.0.0.1:26957", "address of the reference server")
	address := flags.String("url", "http://127.0.0.1:26659", "address the candidate serves")
	live := flags.Int64("live", 50, "blocks committed while the candidate runs")
	interval := flags.Duration("interval", 100*time.Millisecond, "time between live blocks")
	list := flags.String("faults", "kill,kill,kill", "what goes wrong while live blocks arrive, in order: kill, node, repeat, disk, quiet")
	faultSeed := flags.Uint64("fault-seed", 1, "seed for the moment of each fault")
	disk := flags.String("disk", "", "for the disk fault: directory of the candidate's index, on a file system below 1 GiB")
	wait := flags.Duration("wait", time.Minute, "time allowed for the candidate to catch up")
	calls := flags.Int("n", 700, "requests for each seed")
	seeds := flags.Int("seeds", 4, "query seeds, compared at the same time")
	_ = flags.Parse(args)
	if flags.NArg() == 0 || *live < 0 || *live >= *blocks {
		return errors.New("usage: searchbench check [flags] -- CANDIDATE [ARGS], with live below blocks")
	}
	var names []string
	if *list != "" {
		names = strings.Split(*list, ",")
	}
	for _, name := range names {
		if _, ok := faults[name]; !ok {
			return fmt.Errorf("unknown fault %q", name)
		}
	}
	quiet := slices.Contains(names, "quiet")
	names = slices.DeleteFunc(names, func(name string) bool { return name == "quiet" })

	node, err := openFilled(*chain, "", "", *blocks-*live)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, node.Close()) }()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The candidate reads through a link that faults cut. The check itself does
	// not, so it can compare replies at any time.
	link, direct := newLink(*listen), newLink("127.0.0.1:0")
	served := make(chan error, 2)
	for _, listener := range []*flakyListener{link, direct} {
		if err := listener.up(); err != nil {
			return err
		}
		go func() { served <- node.Serve(ctx, listener, 0) }()
	}

	c := &checker{
		ctx: ctx, node: node, link: link, served: served,
		server:    &candidate{command: flags.Args()},
		reference: NewClient("http://" + direct.Addr().String()), tested: NewClient(*address),
		random:   rand.New(rand.NewPCG(*faultSeed, 2)),
		interval: *interval, wait: *wait, blocks: *blocks, disk: *disk,
		wrong: make(chan error, 1),
	}
	if err := c.server.start(); err != nil {
		return err
	}
	defer func() { c.server.kill() }()
	finish := c.askWhileRunning(*blocks - *live)

	for i, name := range names {
		// Spread the faults over the live blocks, each at a random moment
		// between two of them.
		target := *blocks - *live + int64(i+1)**live/int64(len(names)+1)
		if err := c.until("keep running", func() bool { return node.Indexed() >= target }); err != nil {
			return err
		}
		time.Sleep(time.Duration(c.random.Int64N(int64(*interval) + 1)))
		before := coverage(c.tested)
		if err := faults[name](c); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		start, tip := time.Now(), node.Indexed()
		if err := c.until("reach the newest block after fault "+name, func() bool { return highest(c.tested) >= tip }); err != nil {
			return err
		}
		took := time.Since(start).Round(time.Millisecond)
		after := coverage(c.tested)
		if !contains(after, before) {
			return fmt.Errorf("%s: candidate covered %v before and only %v after", name, before, after)
		}
		fmt.Printf("fault %-6s at %v: reached block %d after %s\n", name, before, tip, took)
	}

	if quiet {
		// The connection stays open, but the last three blocks are not
		// announced and no block follows them.
		if err := c.until("keep running", func() bool { return node.Indexed() >= *blocks-3 }); err != nil {
			return err
		}
		node.silent = true
	}
	if err := c.until("keep running", func() bool { return node.Indexed() >= *blocks }); err != nil {
		return err
	}
	start := time.Now()
	if quiet {
		if err := c.until("find blocks that were not announced", func() bool { return highest(c.tested) >= *blocks }); err != nil {
			return err
		}
		fmt.Printf("quiet node: reached block %d after %s\n", *blocks, time.Since(start).Round(time.Millisecond))
		if err := c.restart(); err != nil {
			return err
		}
	}
	if err := c.until("cover all heights", func() bool { return covers(c.tested, *blocks) }); err != nil {
		return err
	}
	fmt.Printf("candidate covers %d blocks, %s after the last block\n", *blocks, time.Since(start).Round(time.Millisecond))
	if err := finish(); err != nil {
		return err
	}
	return compareSeeds(c.reference, c.tested, *chain, *blocks, *calls, *seeds)
}
