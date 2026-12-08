package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// closeDayWithin bounds drizzlectl close-day, which itself gives up on a day after two minutes.
const closeDayWithin = 3 * time.Minute

// CloseDay runs drizzlectl close-day and returns the status of the last batch it printed (a line such as
// "business_date 2026-12-06 status settled records 2 net 4100"). Its error holds the exit status, never the command's
// output.
func (o *Operator) CloseDay(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, closeDayWithin)
	defer cancel()
	var stdout bytes.Buffer
	//nolint:gosec // the binary is the operator's own setting (DRIZZLECTL) and the arguments are fixed
	cmd := exec.CommandContext(ctx, o.drizzlectl, "close-day")
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("drizzlectl close-day: %w", err)
	}
	status := ""
	for line := range strings.SplitSeq(stdout.String(), "\n") {
		if f := strings.Fields(line); len(f) >= 4 && f[0] == "business_date" && f[2] == "status" {
			status = f[3]
		}
	}
	if status == "" {
		return "", errors.New("drizzlectl close-day printed no batch status")
	}
	return status, nil
}

// TraceServices lists the distinct service.name resources in the trace with that ID, read from Tempo at tempoURL. Tempo
// answers 404 until it has ingested the trace, so the caller polls.
func TraceServices(ctx context.Context, tempoURL, traceID string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(tempoURL, "/")+"/api/traces/"+url.PathEscape(traceID), http.NoBody)
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req) //nolint:gosec // the Tempo URL is the test's own setting
	if err != nil {
		return nil, errors.New("tempo did not answer")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tempo answered %d for the trace", resp.StatusCode)
	}
	var doc any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&doc); err != nil {
		return nil, errors.New("tempo sent a trace that is not valid JSON")
	}
	seen := map[string]bool{}
	var walk func(any)
	walk = func(n any) {
		switch n := n.(type) {
		case map[string]any:
			if val, ok := n["value"].(map[string]any); ok && n["key"] == "service.name" {
				if s, ok := val["stringValue"].(string); ok {
					seen[s] = true
				}
			}
			for _, c := range n {
				walk(c)
			}
		case []any:
			for _, c := range n {
				walk(c)
			}
		}
	}
	walk(doc)
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	slices.Sort(out)
	return out, nil
}
