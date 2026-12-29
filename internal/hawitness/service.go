package hawitness

import (
	"context"
	"errors"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func Check(dir, state string) error {
	_, err := load(dir, state)
	return err
}

func notify() error {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return nil
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		return err
	}
	defer c.Close()
	_, err = c.Write([]byte("READY=1"))
	return err
}

func Serve(parent context.Context, dir, state string) error {
	fd, _, err := private(state)
	if err != nil {
		return invalid
	}
	defer unix.Close(fd)
	if unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return invalid
	}
	c, err := load(dir, state)
	if err != nil {
		return err
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || st.Dev != c.stateID.Dev || st.Ino != c.stateID.Ino {
		return invalid
	}
	listeners := make([]*net.TCPListener, len(c.peers))
	for i, p := range c.peers {
		l, e := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(p.Address))
		if e != nil {
			return e
		}
		defer l.Close()
		listeners[i] = l
	}
	ctx, cancel := context.WithDeadline(parent, c.expires)
	defer cancel()
	done := make(chan error, len(listeners))
	for i, l := range listeners {
		go func() { done <- c.power.Serve(ctx, l, c.peers[i]) }()
	}
	left := len(listeners)
	defer func() {
		cancel()
		for ; left > 0; left-- {
			<-done
		}
	}()
	if err := notify(); err != nil {
		return err
	}
	watch := time.NewTicker(time.Second)
	defer watch.Stop()
	for {
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return nil
			}
			return invalid
		case err := <-done:
			left--
			if parent.Err() != nil && errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		case <-watch.C:
			if err := c.verify(); err != nil {
				return err
			}
		}
	}
}
