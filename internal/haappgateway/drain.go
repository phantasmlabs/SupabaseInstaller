package haappgateway

import (
	"context"
	"time"
)

// The admin listener is accessible only from the Envoy container. Start
// graceful draining, leaving the process alive to finish accepted requests.
// With skip_exit, Envoy 1.39 keeps accepting connections even after the drain
// interval. The second POST closes listener sockets immediately, while HTTP
// connections already handed to the worker can complete. Both are retryable.
const beginDrain = `set -eu
for path in 'drain_listeners?graceful&skip_exit' 'drain_listeners'; do
exec 3<>/dev/tcp/127.0.0.1/9901
printf 'POST /%s HTTP/1.1\r\nHost: localhost\r\nContent-Length: 0\r\nConnection: close\r\n\r\n' "$path" >&3
read -r -t 2 proto code reason <&3
test "$code" = 200
exec 3>&-
done`

// Inspect both kernel socket tables inside the gateway network namespace.
// The static listener uses IPv4 port 8080 (1F90). Only TIME_WAIT is safe
// to ignore. Never infer completion from an unavailable admin or Docker RPC.
const checkDrain = `set -eu
for table in /proc/net/tcp /proc/net/tcp6; do
 {
  read -r header
  [[ "$header" == *local_address* ]]
  while read -r slot addr remote state rest; do
   [[ "$addr" == *:* && "$state" =~ ^[0-9A-Fa-f]{2}$ ]]
   if [[ "$addr" == *:1F90 && "$state" != 06 ]]; then echo busy; exit 0; fi
  done
 } <"$table"
done
echo drained`

func drain(ctx context.Context, run command, id string) error {
	// HTTP route timeout is 30s. A slow upload or long-lived connection can
	// exceed the budget; leave the gateway pinned and let reconciliation retry.
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	exec := func(script string) ([]byte, error) {
		return run(ctx, "container", "exec", id, "/usr/bin/bash", "-c", script)
	}
	if _, err := exec(beginDrain); err != nil {
		return unavailable
	}
	for {
		raw, err := exec(checkDrain)
		if err != nil || ctx.Err() != nil {
			return unavailable
		}
		switch string(raw) {
		case "drained\n":
			return nil
		case "busy\n":
			select {
			case <-ctx.Done():
				return unavailable
			case <-time.After(250 * time.Millisecond):
			}
		default:
			return unavailable
		}
	}
}
