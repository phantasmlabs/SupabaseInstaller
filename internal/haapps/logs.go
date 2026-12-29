package haapps

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"supabase-manager/internal/contracts"
)

type logBuffer struct{ buf bytes.Buffer }

func (b *logBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 1<<20 {
		return 0, unavailable
	}
	return b.buf.Write(p)
}

func countLogs(raw []byte, c *contracts.HAAppLogCounts, events *contracts.HAAppLogs) error {
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		_, msg, ok := bytes.Cut(line, []byte(" "))
		if !ok {
			return unavailable
		}
		c.Lines++
		var entry struct {
			Event    string `json:"log_event_id"`
			Level    string `json:"level"`
			Severity string `json:"severity"`
		}
		level := ""
		if json.Unmarshal(msg, &entry) == nil {
			if events != nil && len(entry.Event) > 0 && len(entry.Event) <= 256 {
				if len(events.Events) == contracts.MaxFunctionLogEvents {
					events.Truncated = true
				} else {
					digest := sha256.Sum256([]byte(entry.Event))
					events.Events = append(events.Events, hex.EncodeToString(digest[:16]))
				}
			}
			level = entry.Level
			if level == "" {
				level = entry.Severity
			}
		} else if fields := bytes.Fields(msg[:min(17, len(msg))]); len(fields) > 0 && len(fields[0]) <= 16 {
			level = strings.Trim(string(fields[0]), "[]:")
		}
		switch strings.ToLower(level) {
		case "error", "fatal", "panic", "critical":
			c.Errors++
		case "warn", "warning":
			c.Warnings++
		}
	}
	return nil
}

func (r Runner) Logs(ctx context.Context, q contracts.HAAppRequest) (contracts.HAAppLogs, error) {
	var result contracts.HAAppLogs
	if !r.LocalLogs || q.Action != "check" {
		return result, unavailable
	}
	err := r.visit(ctx, q, docker, func(service, id string) error {
		cmd := exec.CommandContext(ctx, "docker", "logs", "--timestamps", "--since", "10m", "--tail", strconv.Itoa(contracts.HAAppLogTail), id)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		var out, stderr logBuffer
		cmd.Stdout, cmd.Stderr = &out, &stderr
		defer func() { clear(out.buf.Bytes()); clear(stderr.buf.Bytes()) }()
		if cmd.Run() != nil {
			return unavailable
		}
		var events *contracts.HAAppLogs
		counts := &result.Rest
		if service == "functions" {
			counts = &result.Functions
			events = &result
		}
		if countLogs(out.buf.Bytes(), counts, events) != nil || countLogs(stderr.buf.Bytes(), counts, events) != nil {
			return unavailable
		}
		return nil
	})
	if err != nil || !result.Valid(q.Rest, q.Functions) {
		return contracts.HAAppLogs{}, unavailable
	}
	return result, nil
}
