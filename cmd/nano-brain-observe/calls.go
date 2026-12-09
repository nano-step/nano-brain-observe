package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nano-step/nano-brain-observe/internal/record"
)

// recordFilter selects which mcp_tool records calls/tail print. The zero
// value matches everything in the last 24 hours.
type recordFilter struct {
	since, until      time.Time
	tool, client      string
	workspace, status string
	grep              string
}

func (f recordFilter) match(rec record.Record) bool {
	if !rec.Time.Before(f.since) && (f.until.IsZero() || !rec.Time.After(f.until)) {
		// in window
	} else {
		return false
	}
	if f.tool != "" && rec.Tool != f.tool {
		return false
	}
	if f.client != "" && !strings.Contains(rec.Client, f.client) {
		return false
	}
	if f.workspace != "" && rec.Workspace != f.workspace {
		return false
	}
	if f.status != "" && rec.Status != f.status {
		return false
	}
	if f.grep != "" && !strings.Contains(string(rec.Args), f.grep) {
		return false
	}
	return true
}

// scanCalls reads every calls-*.jsonl in dir and returns the mcp_tool records
// matching f, oldest first. Malformed lines are skipped (stats reports them).
func scanCalls(dir string, f recordFilter) ([]record.Record, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "calls-*.jsonl"))
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	var out []record.Record
	for _, p := range paths {
		fh, err := os.Open(p)
		if err != nil {
			return out, err
		}
		br := bufio.NewReader(fh)
		for {
			line, err := br.ReadBytes('\n')
			if len(strings.TrimSpace(string(line))) > 0 {
				var rec record.Record
				if json.Unmarshal(line, &rec) == nil && rec.Kind == record.KindMCPTool && f.match(rec) {
					out = append(out, rec)
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				fh.Close()
				return out, fmt.Errorf("read %s: %w", p, err)
			}
		}
		fh.Close()
	}
	// File order is almost chronological, but rotation boundaries and clock
	// skew can interleave rows; sorting guarantees -limit keeps the newest.
	sort.SliceStable(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, nil
}

func addWindowFlags(fs *flag.FlagSet, since, until *string) {
	fs.StringVar(since, "since", "24h", "window start: a Go duration or days such as 7d")
	fs.StringVar(until, "until", "", "window end: same format, measured back from now")
}

func windowFrom(since, until string) (time.Time, time.Time, error) {
	d, err := parseSince(since)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	start := time.Now().Add(-d)
	var end time.Time
	if until != "" {
		ud, err := parseSince(until)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		end = time.Now().Add(-ud)
	}
	return start, end, nil
}

func addFilterFlags(fs *flag.FlagSet, f *recordFilter) {
	fs.StringVar(&f.tool, "tool", "", "exact tool name, e.g. memory_query")
	fs.StringVar(&f.client, "client", "", "client name substring")
	fs.StringVar(&f.workspace, "workspace", "", "exact workspace hash/name")
	fs.StringVar(&f.status, "status", "", "ok|empty|error")
	fs.StringVar(&f.grep, "grep", "", "substring match on the arguments JSON")
}

// mainArg extracts the most useful single argument for the table view:
// the query text, node, path, or entry, whichever the tool carries.
func mainArg(args json.RawMessage) string {
	if len(args) == 0 {
		return ""
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil {
		return ""
	}
	for _, key := range []string{"query", "node", "path", "entry", "file", "question"} {
		if raw, ok := m[key]; ok {
			var s string
			if json.Unmarshal(raw, &s) == nil && s != "" {
				return trunc(s, 60)
			}
		}
	}
	return ""
}

func trunc(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ") // collapse whitespace/newlines
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func results(rec record.Record) string {
	if rec.ResultCount == nil {
		return "-"
	}
	return fmt.Sprint(*rec.ResultCount)
}

func printCallRow(tw *tabwriter.Writer, rec record.Record) {
	fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
		rec.Time.Format("01-02 15:04:05"), safe(rec.Client), safe(rec.Tool), rec.Status,
		rec.LatencyMs, results(rec), safe(mainArg(rec.Args)))
}

type callsJSONRow struct {
	record.Record
	MainArg string `json:"main_arg,omitempty"`
}

// runCalls implements the "calls" subcommand: one row per tool call.
func runCalls(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("calls", flag.ContinueOnError)
	fs.SetOutput(out)
	dirFlag := fs.String("dir", envOr("NANO_BRAIN_OBSERVE_DIR", defaultDir), "directory of the JSONL call logs")
	var f recordFilter
	var since, until string
	addWindowFlags(fs, &since, &until)
	addFilterFlags(fs, &f)
	limit := fs.Int("limit", 50, "max rows, most recent first in output order (0 = all)")
	asJSON := fs.Bool("json", false, "one JSON object per line instead of a table")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	var err error
	f.since, f.until, err = windowFrom(since, until)
	if err != nil {
		return err
	}
	dir, err := expandHome(*dirFlag)
	if err != nil {
		return err
	}
	recs, err := scanCalls(dir, f)
	if err != nil {
		return err
	}
	// Most recent last in scan order; cap to the newest limit rows.
	if *limit > 0 && len(recs) > *limit {
		recs = recs[len(recs)-*limit:]
	}
	if *asJSON {
		for _, rec := range recs {
			b, err := json.Marshal(callsJSONRow{rec, mainArg(rec.Args)})
			if err != nil {
				return err
			}
			fmt.Fprintln(out, string(b))
		}
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tCLIENT\tTOOL\tSTATUS\tMS\tRESULTS\tARGS")
	for _, rec := range recs {
		printCallRow(tw, rec)
	}
	return tw.Flush()
}

// runShow implements "show <ts-substring>": the full record with the
// response decoded from its JSON string and pretty-printed.
func runShow(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	fs.SetOutput(out)
	dirFlag := fs.String("dir", envOr("NANO_BRAIN_OBSERVE_DIR", defaultDir), "directory of the JSONL call logs")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: nano-brain-observe show <ts-substring>  (e.g. a timestamp copied from calls output)")
	}
	needle := fs.Arg(0)
	dir, err := expandHome(*dirFlag)
	if err != nil {
		return err
	}
	recs, err := scanCalls(dir, recordFilter{since: time.Time{}})
	if err != nil {
		return err
	}
	var matches []record.Record
	for _, rec := range recs {
		if strings.Contains(rec.Time.Format(time.RFC3339Nano), needle) ||
			strings.Contains(rec.Time.Format("01-02 15:04:05"), needle) {
			matches = append(matches, rec)
		}
	}
	if len(matches) == 0 {
		return fmt.Errorf("no tool call matches %q", needle)
	}
	if len(matches) > 1 {
		return fmt.Errorf("%q matches %d calls — paste a longer timestamp", needle, len(matches))
	}
	rec := matches[0]
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s\n", b)
	// The response may be a JSON string holding JSON (nested encoding) or
	// plain JSON; decode whichever form it takes and pretty-print it.
	if rec.Response != "" {
		payload := rec.Response
		var inner string
		if json.Unmarshal([]byte(rec.Response), &inner) == nil && inner != "" {
			payload = inner
		}
		var pretty any
		if json.Unmarshal([]byte(payload), &pretty) == nil {
			if pb, err := json.MarshalIndent(pretty, "", "  "); err == nil {
				fmt.Fprintf(out, "\nresponse (decoded):\n%s\n", pb)
				return nil
			}
		}
		if payload != rec.Response {
			fmt.Fprintf(out, "\nresponse (decoded string):\n%s\n", payload)
		}
	}
	return nil
}

// runTail implements "tail": the most recent rows, optionally following the
// newest log file for appended records.
func runTail(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("tail", flag.ContinueOnError)
	fs.SetOutput(out)
	dirFlag := fs.String("dir", envOr("NANO_BRAIN_OBSERVE_DIR", defaultDir), "directory of the JSONL call logs")
	var f recordFilter
	var since, until string
	addWindowFlags(fs, &since, &until)
	addFilterFlags(fs, &f)
	n := fs.Int("n", 20, "rows to print before following")
	follow := fs.Bool("f", false, "follow the log for new calls")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	var err error
	f.since, f.until, err = windowFrom(since, until)
	if err != nil {
		return err
	}
	dir, err := expandHome(*dirFlag)
	if err != nil {
		return err
	}
	recs, err := scanCalls(dir, f)
	if err != nil {
		return err
	}
	// Seed the dedupe counts from every matching row, not just the displayed
	// tail — otherwise the first follow pass replays all older rows.
	printed := make(map[time.Time]int)
	for _, rec := range recs {
		printed[rec.Time]++
	}
	if *n > 0 && len(recs) > *n {
		recs = recs[len(recs)-*n:]
	}
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tCLIENT\tTOOL\tSTATUS\tMS\tRESULTS\tARGS")
	for _, rec := range recs {
		printCallRow(tw, rec)
	}
	tw.Flush()
	if !*follow {
		return nil
	}
	return followLogs(dir, f, out, tw, printed)
}

// followLogs polls the log files for appended records. printed dedupes rows
// already emitted (same timestamp printed N times means N duplicates seen).
func followLogs(dir string, f recordFilter, out io.Writer, tw *tabwriter.Writer, printed map[time.Time]int) error {
	for {
		time.Sleep(1500 * time.Millisecond)
		recs, err := scanCalls(dir, f)
		if err != nil {
			return err
		}
		seen := make(map[time.Time]int)
		dirty := false
		for _, rec := range recs {
			seen[rec.Time]++
			if seen[rec.Time] > printed[rec.Time] {
				printCallRow(tw, rec)
				printed[rec.Time]++
				dirty = true
			}
		}
		if dirty {
			tw.Flush()
		}
	}
}
