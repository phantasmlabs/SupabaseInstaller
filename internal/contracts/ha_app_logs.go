package contracts

import "strings"

// Counts include both container streams. Raw application text stays on the Agent.
type HAAppLogCounts struct {
	Lines    int `json:"lines"`
	Errors   int `json:"errors"`
	Warnings int `json:"warnings"`
}

const MaxFunctionLogEvents = 100

type HAAppLogs struct {
	// Only reported to Managers requesting per-event deduplication.
	Events    []string       `json:"events,omitempty"`
	Truncated bool           `json:"truncated,omitempty"`
	Rest      HAAppLogCounts `json:"rest"`
	Functions HAAppLogCounts `json:"functions"`
}

const HAAppLogTail = 50

func (v HAAppLogs) Valid(rest, functions int) bool {
	valid := func(c HAAppLogCounts, n int) bool {
		return c.Lines >= 0 && c.Lines <= HAAppLogTail*n && c.Errors >= 0 && c.Errors <= c.Lines && c.Warnings >= 0 && c.Warnings <= c.Lines-c.Errors
	}
	if len(v.Events) > MaxFunctionLogEvents || len(v.Events) > v.Functions.Lines || v.Truncated && len(v.Events) != MaxFunctionLogEvents {
		return false
	}
	for _, key := range v.Events {
		if len(key) != 32 || strings.Trim(key, "0123456789abcdef") != "" {
			return false
		}
	}
	return valid(v.Rest, rest) && valid(v.Functions, functions)
}
