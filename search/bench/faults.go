package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// flakyListener can go down and come back at the same address. Its clients see
// what they see when a node restarts: every connection breaks, new ones are
// refused for a while, and the same chain is there afterwards.
type flakyListener struct {
	address string

	mu     sync.Mutex
	change *sync.Cond
	inner  net.Listener // nil while down
	closed bool
	open   map[net.Conn]struct{}
}

func newLink(address string) *flakyListener {
	l := &flakyListener{address: address, open: make(map[net.Conn]struct{})}
	l.change = sync.NewCond(&l.mu)
	return l
}

func (l *flakyListener) up() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	inner, err := net.Listen("tcp", l.address)
	if err != nil {
		return err
	}
	l.inner, l.address = inner, inner.Addr().String() // keep a port the system chose
	l.change.Broadcast()
	return nil
}

func (l *flakyListener) down() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inner != nil {
		_ = l.inner.Close()
		l.inner = nil
	}
	for connection := range l.open {
		_ = connection.Close()
	}
	clear(l.open)
}

// Accept waits while the listener is down.
func (l *flakyListener) Accept() (net.Conn, error) {
	for {
		l.mu.Lock()
		for l.inner == nil && !l.closed {
			l.change.Wait()
		}
		inner, closed := l.inner, l.closed
		l.mu.Unlock()
		if closed {
			return nil, net.ErrClosed
		}
		connection, err := inner.Accept()

		l.mu.Lock()
		current := l.inner == inner
		if err == nil && current {
			l.open[connection] = struct{}{}
			l.mu.Unlock()
			return &trackedConn{connection, l}, nil
		}
		l.mu.Unlock()
		if err == nil {
			_ = connection.Close() // accepted just before going down
		} else if current {
			return nil, err
		}
	}
}

func (l *flakyListener) Close() error {
	l.down()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	l.change.Broadcast()
	return nil
}

type address string

func (address) Network() string  { return "tcp" }
func (a address) String() string { return string(a) }

func (l *flakyListener) Addr() net.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	return address(l.address)
}

type trackedConn struct {
	net.Conn
	listener *flakyListener
}

func (c *trackedConn) Close() error {
	c.listener.mu.Lock()
	delete(c.listener.open, c.Conn)
	c.listener.mu.Unlock()
	return c.Conn.Close()
}

// fillDisk writes a file that takes all free space in dir, and returns its
// path. It refuses file systems that other programs are likely to use.
func fillDisk(dir string) (string, error) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(dir, &fs); err != nil {
		return "", fmt.Errorf("the disk fault needs -disk: %w", err)
	}
	if size := fs.Blocks * uint64(fs.Bsize); size >= 1<<30 {
		return "", fmt.Errorf("%s is on a file system of %d bytes, the disk fault needs one below 1 GiB", dir, size)
	}
	path := filepath.Join(dir, "ballast")
	file, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	for _, chunk := range []int{1 << 20, 4 << 10} {
		for err = nil; err == nil; {
			_, err = file.Write(make([]byte, chunk))
		}
		if !errors.Is(err, syscall.ENOSPC) {
			return "", errors.Join(err, os.Remove(path))
		}
	}
	return path, nil
}

// contains reports whether the ranges in outer include every height of inner.
func contains(outer, inner [][2]int64) bool {
	for _, r := range inner {
		found := false
		for _, o := range outer {
			found = found || o[0] <= r[0] && r[1] <= o[1]
		}
		if !found {
			return false
		}
	}
	return true
}

// askWhileRunning keeps searching the candidate for heights the node had from
// the start. The candidate may refuse, because it is down or has not indexed
// them yet, but an answer must equal the node's. The first wrong answer goes to
// c.wrong. The returned function ends the searches.
func (c *checker) askWhileRunning(last int64) (finish func() error) {
	stop, done := make(chan struct{}), make(chan struct{})
	answered, refused := 0, 0
	go func() {
		defer close(done)
		for cycle := int64(0); ; cycle++ {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			// A repeated transaction is found only at its last height, which
			// may not be indexed yet. No height in this range is part of a
			// repetition across blocks, so its answer never changes.
			low := cycle%max(1, last/repeatCycle)*repeatCycle + 1
			high := min(low+repeatCycle-20, last)
			params := map[string]any{"query": fmt.Sprintf("tx.height >= %d AND tx.height <= %d", low, high), "per_page": "100"}
			got, err := c.tested.Post("tx_search", params)
			if err != nil || got.isError() {
				refused++
				continue
			}
			want, err := c.reference.Post("tx_search", params)
			if err != nil {
				c.wrong <- err
				return
			}
			if path, w, g, differs := firstDifference("", want.Body, got.Body); differs {
				c.wrong <- fmt.Errorf("wrong answer while running to %s: %s is %.200v, node has %.200v", params["query"], path, g, w)
				return
			}
			answered++
		}
	}()
	return func() error {
		close(stop)
		<-done
		fmt.Printf("searches while running: %d answered, %d refused\n", answered, refused)
		select {
		case err := <-c.wrong:
			return err
		default:
		}
		if answered == 0 {
			return errors.New("candidate answered no search while it ran")
		}
		return nil
	}
}
