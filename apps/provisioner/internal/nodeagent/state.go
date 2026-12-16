// Package nodeagent is an explicit, separate mode of the provisioner binary.
// It does not load the local Manager token or construct a project backend.
package nodeagent

import (
	"encoding/json"
	"errors"

	"os"
	"path/filepath"
	"syscall"
	"time"

	"supabase-manager/internal/nodeidentity"
)

const (
	pending = "pending.json"
	active  = "active.json"
)

type state struct {
	ID      string               `json:"id"`
	Address string               `json:"address"`
	Pair    nodeidentity.KeyPair `json:"identity"`
	Grant   nodeidentity.Grant   `json:"grant"`
}

func checkDir(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return errors.New("invalid NODE_STATE_DIR")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("node state directory must be private (0700)")
	}
	return nil
}

// Serialize both registration steps across short-lived containers sharing
// the same state directory. The running Agent keeps its in-memory key.
func withLock(dir string, fn func() error) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("another node setup is in progress")
	}
	return fn()
}

func load(dir, name string) (state, error) {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return state{}, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 16384 {
		return state{}, errors.New("invalid node state file or permissions")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return state{}, err
	}
	var value state
	if json.Unmarshal(data, &value) != nil || value.ID == "" || value.Address == "" {
		return state{}, nodeidentity.ErrIdentity
	}
	return value, nil
}

func save(dir, name string, value state) error {
	f, err := os.CreateTemp(dir, ".agent-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(value); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

func prepare(dir, id, address string) (state, error) {
	previous, err := load(dir, active)
	if err == nil && (previous.ID != id || previous.Address != address) {
		return state{}, errors.New("node already bound to a different identity")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return state{}, err
	}
	staged, err := load(dir, pending)
	if err == nil {
		if staged.ID != id || staged.Address != address {
			return state{}, errors.New("pending identity does not match")
		}
		// Idempotent retry, except after a crash between publication and cleanup.
		if nodeidentity.Fingerprint(staged.Pair.Certificate) != nodeidentity.Fingerprint(previous.Pair.Certificate) {
			if staged.Pair.ValidateAgent(id, address, time.Now()) != nil {
				return state{}, errors.New("pending identity is invalid or expired")
			}
			return staged, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return state{}, err
	}
	pair, err := nodeidentity.NewAgent(id, address, time.Now())
	if err != nil {
		return state{}, err
	}
	staged = state{ID: id, Address: address, Pair: pair}
	return staged, save(dir, pending, staged)
}
