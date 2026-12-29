// Package report captures typed plan information alongside existing human
// output. JSON excludes database URLs, SQL statements and manifest defaults.
package report

import (
	"fmt"
	"io"
)

type Change struct {
	Action string `json:"action"`
	Object string `json:"object"`
}

type Revision struct {
	StagingIndex string `json:"staging_index,omitempty"`
	ID           int64  `json:"id"`
	State        string `json:"state"`
	Steps        int    `json:"steps"`
}

type Result struct {
	Copied    int64      `json:"copied,omitempty"`
	Batches   int        `json:"batches,omitempty"`
	Remaining *int64     `json:"remaining,omitempty"`
	Documents *int64     `json:"documents,omitempty"`
	PlanID    string     `json:"plan_id,omitempty"`
	Operation string     `json:"operation"`
	Engine    string     `json:"engine,omitempty"`
	Status    string     `json:"status"`
	Changes   []Change   `json:"changes"`
	Blocked   []string   `json:"blocked"`
	Revisions []Revision `json:"revisions"`
}

// Write suppresses the free-form text stream when a JSON report was requested.
func (r *Result) Write(b []byte) (int, error) { return len(b), nil }

func New(operation string) *Result {
	return &Result{Operation: operation, Status: "ok", Changes: []Change{}, Blocked: []string{}, Revisions: []Revision{}}
}

func Add(out io.Writer, action, object string) {
	if r, ok := out.(*Result); ok {
		r.Changes = append(r.Changes, Change{action, object})
	}
}

func Block(out io.Writer, reason string) {
	if r, ok := out.(*Result); ok {
		r.Blocked = append(r.Blocked, reason)
	}
}

func History(out io.Writer, entries []Revision) error {
	if r, ok := out.(*Result); ok {
		r.Revisions = append(r.Revisions, entries...)
		return nil
	}
	if len(entries) == 0 {
		_, err := fmt.Fprintln(out, "No active revisions")
		return err
	}
	if _, err := fmt.Fprintln(out, "REVISION  STATE       STEPS"); err != nil {
		return err
	}
	for _, entry := range entries {
		if _, err := fmt.Fprintf(out, "%-9d %-11s %d\n", entry.ID, entry.State, entry.Steps); err != nil {
			return err
		}
	}
	return nil
}
