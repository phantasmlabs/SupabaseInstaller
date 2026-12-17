package hareadcache

import (
	"bytes"
	"net/http"
	"strconv"
)

// EnableCommerce is only for the opt-in commerce schema. Call before Ready or serving.
func (c *Proxy) EnableCommerce(read, write int) {
	c.orders = newOrderCache()
	c.stock = make(map[string]int64)
	c.namespace += "commerce:"
	c.limits = NewLimits(read, write)
	c.transport = c.limits.Wrap(c.transport)
	c.pass.Transport = c.transport
}

// Stock changes arrive in commit order from the writer. Keep the immutable
// page and overlay only the exact integer spans, including on Redis fills.
func (c *Proxy) Stock(id string, value int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.ready {
		return
	}
	if len(c.stock) >= 100000 {
		c.resetLocked()
	}
	c.stock[id] = value
	c.updates.Add(1)
}

type span struct{ start, end int }

// The commerce projection has only scalar columns. Reject an unexpected
// shape instead of accidentally rewriting a nested value or JSON string.
func stockSpans(body []byte, count int) []span {
	var spans []span
	const key = `"stock"`
	for pos := 0; pos < len(body); {
		i := bytes.Index(body[pos:], []byte(key))
		if i < 0 {
			break
		}
		i += pos + len(key)
		for i < len(body) && (body[i] == ' ' || body[i] == '\t') {
			i++
		}
		if i >= len(body) || body[i] != ':' {
			return nil
		}
		i++
		for i < len(body) && (body[i] == ' ' || body[i] == '\t') {
			i++
		}
		j := i
		for j < len(body) && body[j] >= '0' && body[j] <= '9' {
			j++
		}
		if j == i || j == len(body) || !bytes.ContainsRune([]byte(",} \t\r\n"), rune(body[j])) {
			return nil
		}
		spans = append(spans, span{i, j})
		pos = j
	}
	if len(spans) != count || count == 0 || bytes.Count(body, []byte("{")) != count || bytes.Count(body, []byte("[")) != 1 {
		return nil
	}
	return spans
}

func (c *Proxy) deliver(w http.ResponseWriter, p *page) {
	if c.orders == nil {
		send(w, p)
		return
	}
	// Snapshot stock atomically but move JSON construction out of the
	// shared order, catalog and invalidation lock for ordinary pages.
	if c.p6 && len(p.spans) <= 64 {
		var values [64]int64
		var active uint64
		c.mu.Lock()
		for i := range p.spans {
			if v, ok := c.stock[p.IDs[i]]; ok {
				values[i] = v
				active |= 1 << i
			}
		}
		c.mu.Unlock()
		if active == 0 {
			send(w, p)
			return
		}
		out := make([]byte, 0, len(p.Body)+16)
		start := 0
		for i, s := range p.spans {
			if active&(1<<i) != 0 {
				out = append(out, p.Body[start:s.start]...)
				out = strconv.AppendInt(out, values[i], 10)
				start = s.end
			}
		}
		result := *p
		result.Body = append(out, p.Body[start:]...)
		c.overlays.Add(1)
		send(w, &result)
		return
	}
	var out []byte
	start := 0
	c.mu.Lock()
	for i, s := range p.spans {
		if v, ok := c.stock[p.IDs[i]]; ok {
			if out == nil {
				out = make([]byte, 0, len(p.Body)+16)
			}
			out = append(out, p.Body[start:s.start]...)
			out = strconv.AppendInt(out, v, 10)
			start = s.end
		}
	}
	c.mu.Unlock()
	if out == nil {
		send(w, p)
		return
	}
	result := *p
	result.Body = append(out, p.Body[start:]...)
	c.overlays.Add(1)
	send(w, &result)
}
