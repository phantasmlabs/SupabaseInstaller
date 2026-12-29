package haedge

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"time"
)

type message struct{ Server, Seats, Action, Seat string }
type reply struct {
	Load    *LoadSnapshot `json:",omitempty"`
	OK      bool
	Request message
	Held    string
}

func (e *Edge) ServeControl(c net.Conn) {
	defer c.Close()
	if !e.control.TryLock() {
		return
	}
	defer e.control.Unlock()
	dec := json.NewDecoder(c)
	dec.DisallowUnknownFields()
	enc := json.NewEncoder(c)
	for i := 0; ; i++ {
		if c.SetDeadline(time.Now().Add(15*time.Minute)) != nil {
			return
		}
		var q message
		if dec.Decode(&q) != nil || q.Server != e.server || q.Seats != e.seats {
			return
		}
		if i == 0 {
			if q.Action != "open" || q.Seat != "" {
				return
			}
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			err := e.change(ctx, q.Action, q.Seat)
			cancel()
			if err != nil {
				return
			}
		}
		response := reply{OK: true, Request: q, Held: e.held}
		if i == 0 {
			response.Load = e.loadSnapshot()
		}
		if enc.Encode(response) != nil {
			return
		}
	}
}

type Session struct {
	load                *LoadSnapshot
	c                   net.Conn
	dec                 *json.Decoder
	server, seats, held string
	stop                func() bool
}

func Open(ctx context.Context, dir, server, seats string) (*Session, error) {
	if !serverID.MatchString(server) || !layout.MatchString(seats) || !filepath.IsAbs(dir) {
		return nil, invalid
	}
	d := net.Dialer{Timeout: 3 * time.Second}
	c, err := d.DialContext(ctx, "unix", filepath.Join(dir, server+".sock"))
	if err != nil {
		return nil, invalid
	}
	s := &Session{c: c, server: server, seats: seats, dec: json.NewDecoder(c)}
	s.stop = context.AfterFunc(ctx, func() { c.Close() })
	if s.send("open", "") != nil {
		s.Close()
		return nil, invalid
	}
	return s, nil
}
func (s *Session) Close()                    { s.stop(); s.c.Close() }
func (s *Session) Held() string              { return s.held }
func (s *Session) Hold(seat string) error    { return s.send("hold", seat) }
func (s *Session) Release(seat string) error { return s.send("release", seat) }
func (s *Session) send(action, seat string) error {
	q := message{s.server, s.seats, action, seat}
	var r reply
	if s.c.SetDeadline(time.Now().Add(50*time.Second)) != nil || json.NewEncoder(s.c).Encode(q) != nil || s.dec.Decode(&r) != nil || !r.OK || r.Request != q {
		return invalid
	}
	if r.Held != "" && (len(r.Held) != 1 || !strings.Contains(s.seats, r.Held)) || action == "hold" && r.Held != seat || action == "release" && r.Held != "" {
		return invalid
	}
	if action == "open" {
		s.load = r.Load
	}
	s.held = r.Held
	return nil
}
