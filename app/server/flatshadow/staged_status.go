//go:build nibiru_flat_staged

package flatshadow

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	statusFile  = "flat-copy.status"
	statusStale = time.Minute
	tooFar      = 100 // blocks that a copy may be behind and still count as ready
)

var statusEvery = 5 * time.Second // a variable for tests

// Status says whether a node that has a switch height could switch now without a
// long comparison or import while it is stopped.
type Status struct {
	Time         time.Time `json:"time"`
	SwitchHeight int64     `json:"switch_height"` // the first block that needs the flat store
	NodeHeight   int64     `json:"node_height"`
	CopyHeight   int64     `json:"copy_height"` // the last block that was compared with IAVL
	Ready        bool      `json:"ready"`
	Missing      string    `json:"missing,omitempty"` // why it is not ready
}

// ReadStatus returns what the running node last wrote. It needs no database, so
// it works while the node holds them. It fails if the status is out of date, or if
// the node runs on the flat store already.
func ReadStatus(dataDir string) (status Status, err error) {
	// Not OwnsStore, which can open flat.db, and the running node has locked it.
	if used, err := exists(filepath.Join(dataDir, usedFile)); err != nil {
		return status, err
	} else if used {
		return status, errors.New("this node has switched, its state is in the flat store")
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, statusFile))
	if errors.Is(err, os.ErrNotExist) {
		return status, fmt.Errorf("no node with --%s and --%s has run here", Flag, SwitchFlag)
	} else if err != nil {
		return status, err
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		return status, fmt.Errorf("%s: %w", statusFile, err)
	}
	if age := time.Since(status.Time); age > statusStale {
		return status, fmt.Errorf("the last status is %s old: the node is stopped, hangs, or runs without --%s and --%s",
			age.Round(time.Second), Flag, SwitchFlag)
	}
	return status, nil
}

// progress is what the goroutines of the copy report for the status. An empty
// text means that nothing is missing.
type progress struct {
	mu               sync.Mutex
	height           int64
	compared, tables string
}

func (p *progress) setCompared(height int64, missing string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.height, p.compared = height, missing
}

func (p *progress) setChecked(missing string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tables = missing
}

func (s *Shadow) status() Status {
	s.progress.mu.Lock()
	out := Status{SwitchHeight: s.switchAt, CopyHeight: s.progress.height}
	compared, tables := s.progress.compared, s.progress.tables
	s.progress.mu.Unlock()

	if err := s.refuseDiffers(); err != nil {
		out.Missing = err.Error()
	} else if err := s.planned(s.refuseUpgrade(s.appDB, s.switchAt)); err != nil {
		out.Missing = err.Error()
	} else if err := s.guard.Err(); err != nil {
		out.Missing = "there is no usable flat copy, restart the node to import it again: " + err.Error()
	} else if s.store.Load() == nil {
		out.Missing = "the flat copy is still being imported"
	} else if blocks, height := s.sink.behind(); blocks > 0 { // before Range, which waits for the write
		out.NodeHeight = height
		out.Missing = "blocks wait in memory for the journal of the flat copy, because the disk is slow"
	} else if _, out.NodeHeight, _ = s.journal.Range(); out.NodeHeight > out.CopyHeight+tooFar {
		out.Missing = "the flat copy or its comparison is more than 100 blocks behind the node"
	} else if compared != "" {
		out.Missing = compared
	} else {
		out.Missing = tables
	}
	out.Ready = out.Missing == ""
	out.Time = time.Now().UTC() // last, because the lines above can wait for a disk
	return out
}

// tellStatus writes the status for ReadStatus, and logs it when it changes and
// again every remindEvery, so that an operator can act long before the switch.
func (s *Shadow) tellStatus() {
	defer close(s.told)
	defer s.guard.caught()
	tick := time.NewTicker(statusEvery)
	defer tick.Stop()
	var logged, failed time.Time
	last := "none yet"
	for {
		status := s.status()
		select {
		case <-s.quit:
			return // Stop has ended the copy, which is no news
		default:
		}
		if status.Missing != last || time.Since(logged) >= remindEvery {
			last, logged = status.Missing, time.Now()
			if status.Ready {
				s.logger.Info("ready to switch to the flat store", "switch_height", s.switchAt, "node_height", status.NodeHeight, "copy_height", status.CopyHeight)
			} else {
				s.logger.Info("not ready to switch to the flat store", "switch_height", s.switchAt, "node_height", status.NodeHeight,
					"copy_height", status.CopyHeight, "missing", status.Missing)
			}
		}
		if err := s.writeStatus(status); err != nil && time.Since(failed) >= remindEvery {
			failed = time.Now()
			s.logger.Error("cannot write the status of the flat copy", "error", err.Error())
		}
		select {
		case <-s.quit:
			return
		case <-tick.C:
		}
	}
}

func (s *Shadow) writeStatus(status Status) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	path := filepath.Join(s.dataDir, statusFile)
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}
