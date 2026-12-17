// One non-root process and private repository per project.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/minio/minio-go/v7"
	"github.com/minio/sio"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"sort"
	"sync"
	"syscall"
	"time"
)

type Entry struct {
	ID                string
	At                time.Time
	Legacy, Remote    bool
	Destination, Copy string
}
type State struct {
	Copies                 map[string]string
	Policy                 Policy
	Points                 []Entry
	LastDay, Busy, Message string
}

var mu sync.Mutex
var project = os.Getenv("RECOVERY_PROJECT")
var key []byte
var state = State{Policy: Policy{UTC: "02:00", Days: 30, Provider: "Local"}}
var validID = regexp.MustCompile("^[a-f0-9]{32}$")

func save() {
	raw, e := json.Marshal(state)
	must(e)
	data, e := seal(raw)
	must(e)
	must(os.WriteFile("catalog.new", data, 0600))
	must(os.Rename("catalog.new", "catalog"))
}
func must(e error) {
	if e != nil {
		log.Fatal(e)
	}
}
func legacy() []Entry {
	var jobs []struct {
		BackupID   string
		Verified   bool
		FinishedAt time.Time
	}
	raw, e := os.ReadFile("/legacy/jobs.json")
	if e != nil || json.Unmarshal(raw, &jobs) != nil {
		return nil
	}
	var out []Entry
	for _, j := range jobs {
		if j.Verified && validID.MatchString(j.BackupID) {
			out = append(out, Entry{ID: j.BackupID, At: j.FinishedAt, Legacy: true})
		}
	}
	return out
}
func (p Policy) dest() string { return p.Provider + "/" + p.Account + "/" + p.Region + "/" + p.Bucket }
func expire(ctx context.Context, p Policy, now time.Time, points []Entry) ([]Entry, error) {
	// Keep at least the latest verified copy. Never touch imported or unreplicated points.
	var keep []Entry
	var failure error
	for i, b := range points {
		if i == 0 || b.Legacy || b.At.AddDate(0, 0, p.Days).After(now) || b.Destination != "" && (!b.Remote || b.Destination != p.dest()) {
			keep = append(keep, b)
			continue
		}
		var e error
		if b.Remote {
			var c *minio.Client
			c, e = p.remote()
			if e == nil {
				e = c.RemoveObject(ctx, p.Bucket, object(b.ID), minio.RemoveObjectOptions{})
			}
		}
		if e == nil {
			e = os.Remove(b.ID + ".sio")
			if os.IsNotExist(e) {
				e = nil
			}
		}
		if e != nil {
			failure = e
			keep = append(keep, b)
		}
	}
	return keep, failure
}
func start(action string, b Entry) {
	state.Busy = action
	state.Message = ""
	save()
	p := state.Policy
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
		defer cancel()
		var e error
		msg := "Backup verified"
		if action == "backup" || action == "scheduled" {
			var buf [16]byte
			rand.Read(buf[:])
			b = Entry{ID: hex.EncodeToString(buf[:]), At: time.Now().UTC()}
			e = capture(ctx, b.ID)
			if e == nil {
				if p.Provider != "Local" {
					b.Destination = p.dest()
					e = upload(ctx, p, b.ID)
					b.Remote = e == nil
					msg = "Local backup verified. Off-site upload failed."
				}
				mu.Lock()
				state.Points = append([]Entry{b}, state.Points...)
				points := state.Points
				save()
				mu.Unlock()
				if e == nil {
					msg = "Backup verified. Retention cleanup failed."
					points, e = expire(ctx, p, time.Now().UTC(), points)
					mu.Lock()
					state.Points = points
					mu.Unlock()
				}
			} else {
				msg = "Backup or verification failed."
			}
			if e == nil {
				msg = "Backup verified"
			}
		} else {
			msg = "Recovery failed. Source database unchanged."
			var name string
			name, e = recoverCopy(ctx, p, b, action == "remote")
			if e == nil {
				msg = "Recovered and verified in /vault/" + name
				mu.Lock()
				if state.Copies == nil {
					state.Copies = map[string]string{}
				}
				state.Copies[b.ID] = name
				for i, x := range state.Points {
					if x.ID == b.ID {
						state.Points[i].Copy = name
					}
				}
				mu.Unlock()
			}
		}
		if e != nil {
			log.Printf("%s: %T", action, e)
			var pe *os.PathError
			if errors.As(e, &pe) {
				log.Print(pe)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		state.Message = msg
		state.Busy = ""
		save()
	}()
}
func schedule(now time.Time) {
	mu.Lock()
	defer mu.Unlock()
	day := now.UTC().Format("2006-01-02")
	if state.Policy.Enabled && state.Busy == "" && state.LastDay < day && now.UTC().Format("15:04") >= state.Policy.UTC {
		state.LastDay = day
		start("scheduled", Entry{})
	}
}
func serve(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	defer mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path != "/"+project {
		w.WriteHeader(404)
		return
	}
	if r.Method == "POST" {
		if state.Busy != "" {
			w.WriteHeader(409)
			return
		}
		var in struct {
			Action, ID string
			Policy     Policy
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil {
			w.WriteHeader(400)
			return
		}
		switch in.Action {
		case "save":
			p := in.Policy
			if p.Provider == "Local" {
				p.Access = ""
				p.Secret = ""
				p.Region = ""
				p.Account = ""
				p.Bucket = ""
			} else if p.dest() == state.Policy.dest() && p.Secret == "" && p.Access == "" {
				p.Access = state.Policy.Access
				p.Secret = state.Policy.Secret
			}
			if p.validate() != nil {
				w.WriteHeader(400)
				return
			}
			state.Policy = p
			state.Message = "Policy saved"
			save()
		case "backup":
			start("backup", Entry{})
		case "remote":
			if state.Policy.Provider == "Local" || !validID.MatchString(in.ID) {
				w.WriteHeader(400)
				return
			}
			start("remote", Entry{ID: in.ID})
		case "restore":
			for _, b := range append(legacy(), state.Points...) {
				if b.ID == in.ID {
					start(in.Action, b)
					break
				}
			}
			if state.Busy == "" {
				w.WriteHeader(409)
				return
			}
		default:
			w.WriteHeader(400)
			return
		}
	}
	out := state
	out.Policy.Secret = ""
	out.Policy.Access = ""
	out.Points = append(legacy(), state.Points...)
	for i, b := range out.Points {
		if c := state.Copies[b.ID]; c != "" {
			out.Points[i].Copy = c
		}
	}
	sort.Slice(out.Points, func(i, j int) bool { return out.Points[i].At.After(out.Points[j].At) })
	json.NewEncoder(w).Encode(out)
}
func main() {
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,75}$`).MatchString(project) {
		log.Fatal("invalid project")
	}
	must(os.Chdir("/vault"))
	socket := "/ops/recovery-" + project + ".sock"
	if len(os.Args) == 2 && os.Args[1] == "probe" {
		c, e := net.DialTimeout("unix", socket, time.Second)
		must(e)
		defer c.Close()
		must(c.SetDeadline(time.Now().Add(2 * time.Second)))
		_, e = fmt.Fprintf(c, "GET /%s HTTP/1.0\r\n\r\n", project)
		must(e)
		response, e := http.ReadResponse(bufio.NewReader(c), nil)
		must(e)
		defer response.Body.Close()
		if response.StatusCode != 200 {
			log.Fatal("unavailable")
		}
		return
	}
	lock, err := os.OpenFile("leader.lock", os.O_CREATE|os.O_RDWR, 0600)
	must(err)
	defer lock.Close()
	must(syscall.Flock(int(lock.Fd()), syscall.LOCK_EX))
	host, err := os.Hostname()
	must(err)
	must(os.WriteFile("active", []byte(host), 0600))
	var e error
	key, e = os.ReadFile("/run/recovery.key")
	must(e)
	if len(key) != 32 {
		log.Fatal("expected 32-byte key")
	}
	if data, e := os.ReadFile("catalog"); e == nil {
		var plain bytes.Buffer
		_, e = sio.Decrypt(&plain, bytes.NewReader(data), config("policy"))
		must(e)
		must(json.Unmarshal(plain.Bytes(), &state))
		if state.Busy != "" {
			state.Message = "Interrupted. Check repository."
			state.Busy = ""
			save()
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		must(e)
	}

	os.Remove(socket)
	l, e := net.Listen("unix", socket)
	must(e)
	must(os.Chmod(socket, 0660))
	go func() {
		for {
			schedule(time.Now())
			time.Sleep(15 * time.Second)
		}
	}()
	must(http.Serve(l, http.HandlerFunc(serve)))
}
