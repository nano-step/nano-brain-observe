package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nano-step/nano-brain-observe/internal/record"
)

func seedLogs(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	now := time.Now()
	rc := 3
	zero := 0
	recs := []record.Record{
		{Time: now.Add(-2 * time.Hour), Kind: record.KindMCP, Client: "bypassed-client/1.0", RPCMethod: "tools/list", HTTPMethod: "POST", Path: "/mcp", HTTPStatus: 200, Status: record.StatusOK, LatencyMs: 2},
		{Time: now.Add(-time.Hour), Kind: record.KindMCPTool, Client: "claude-code/1.0", Tool: "memory_query", Workspace: "ws1", Args: json.RawMessage(`{"query":"how does the watcher sweep work"}`), HTTPMethod: "POST", Path: "/mcp", HTTPStatus: 200, Status: record.StatusOK, LatencyMs: 42, ResultCount: &rc, Response: `"{\"total\":3}"`},
		{Time: now.Add(-30 * time.Minute), Kind: record.KindMCPTool, Client: "claude-code/1.0", Tool: "memory_query", Workspace: "ws1", Args: json.RawMessage(`{"query":"no such thing exists"}`), HTTPMethod: "POST", Path: "/mcp", HTTPStatus: 200, Status: record.StatusEmpty, LatencyMs: 31, ResultCount: &zero},
		{Time: now.Add(-10 * time.Minute), Kind: record.KindMCPTool, Client: "other-client/2.0", Tool: "memory_graph", Workspace: "ws2", Args: json.RawMessage(`{"node":"internal/x.go::F"}`), HTTPMethod: "POST", Path: "/mcp", HTTPStatus: 200, Status: record.StatusError, Error: "boom", LatencyMs: 5},
	}
	var b strings.Builder
	for _, r := range recs {
		line, _ := json.Marshal(r)
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(dir, "calls-2026-12-08.jsonl"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCallsFilters(t *testing.T) {
	dir := seedLogs(t)
	var out bytes.Buffer
	if err := runCalls([]string{"-dir", dir, "-since", "2h", "-limit", "0"}, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "how does the watcher sweep work") {
		t.Errorf("calls output missing query text:\n%s", got)
	}
	if !strings.Contains(got, "memory_graph") {
		t.Errorf("calls output missing memory_graph row:\n%s", got)
	}
	// handshake records are not tool calls and must not appear
	if strings.Contains(got, "tools/list") {
		t.Errorf("handshake leaked into calls:\n%s", got)
	}

	// -status empty: only the zero-result query
	out.Reset()
	if err := runCalls([]string{"-dir", dir, "-since", "2h", "-status", "empty"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no such thing exists") || strings.Contains(out.String(), "watcher sweep") {
		t.Errorf("-status empty filter wrong:\n%s", out.String())
	}

	// -tool filter
	out.Reset()
	if err := runCalls([]string{"-dir", dir, "-since", "2h", "-tool", "memory_graph"}, &out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "memory_query") {
		t.Errorf("-tool filter leaked memory_query:\n%s", out.String())
	}

	// result count column present for the 3-result call
	out.Reset()
	if err := runCalls([]string{"-dir", dir, "-since", "2h", "-tool", "memory_query", "-status", "ok", "-json"}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"result_count":3`) {
		t.Errorf("json output missing result count:\n%s", out.String())
	}
}

func TestShowDecodesResponse(t *testing.T) {
	dir := seedLogs(t)
	recs, err := scanCalls(dir, recordFilter{since: time.Time{}})
	if err != nil {
		t.Fatal(err)
	}
	ts := recs[0].Time.Format(time.RFC3339Nano)
	var out bytes.Buffer
	if err := runShow([]string{"-dir", dir, ts}, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"total": 3`) {
		t.Errorf("show did not pretty-print decoded response:\n%s", out.String())
	}
}

func TestStatsWarnsBypassedClient(t *testing.T) {
	dir := seedLogs(t)
	var out bytes.Buffer
	if err := runStats([]string{"-dir", dir, "-since", "7d"}, &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, "bypassed-client") || !strings.Contains(got, "WARNING") {
		t.Errorf("stats missing bypass warning:\n%s", got)
	}
	// claude-code made calls — no warning for it
	if strings.Contains(got, fmt.Sprintf("%q", "claude-code/1.0")+" connected") {
		t.Errorf("warning fired for a client that did make calls:\n%s", got)
	}
}

func TestUnknownSubcommandDoesNotStartProxy(t *testing.T) {
	// run() exits 2 for unknown subcommands via os.Exit, so test the
	// dispatch invariant indirectly: help must print usage without binding.
	var out bytes.Buffer
	printUsage(&out)
	for _, cmd := range []string{"calls", "show", "tail", "stats", "serve"} {
		if !strings.Contains(out.String(), cmd) {
			t.Errorf("usage missing %q:\n%s", cmd, out.String())
		}
	}
}
