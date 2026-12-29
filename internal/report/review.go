package report

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
)

type reviewKey struct{}
type review struct {
	expected string
	strict   bool
}

var ErrBlocked = errors.New("migration plan is blocked")
var ErrStale = errors.New("plan does not match approval. Review a fresh plan for this target")

// WithReview carries request-scoped CLI controls into the inspection transaction.
func WithReview(ctx context.Context, expected string, strict bool) (context.Context, error) {
	if expected != "" {
		if b, err := hex.DecodeString(expected); err != nil || len(b) != sha256.Size {
			return ctx, errors.New("--expect-plan requires a 64-character plan ID")
		}
	}
	return context.WithValue(ctx, reviewKey{}, review{expected, strict}), nil
}

func Approved(ctx context.Context) bool {
	r, _ := ctx.Value(reviewKey{}).(review)
	return r.expected != ""
}

// Include routing information, never connection credentials or TLS options.
func destination(engine, target string) (string, error) {
	if engine == "sqlite" {
		return filepath.Abs(target)
	}
	u, err := url.Parse(target)
	if err != nil {
		return "", errors.New("cannot identify database target")
	}
	q := u.Query()
	routing := url.Values{}
	for _, k := range []string{"host", "hostaddr", "port", "dbname", "service", "replicaSet"} {
		if v := q[k]; len(v) > 0 {
			routing[k] = v
		}
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawQuery: routing.Encode()}).String(), nil
}

// Review uses the schema inspected for this operation under the adapter's
// migration lock. Encoding JSON sorts map keys and separates all inputs.
func Review(ctx context.Context, out io.Writer, op, engine, target string, data []byte, schema any, blocked bool) error {
	r, _ := ctx.Value(reviewKey{}).(review)
	if op != "plan" && (op != "apply" || r.expected == "") {
		return nil
	}
	if blocked && op == "plan" {
		if r.strict {
			return ErrBlocked
		}
		return nil
	}
	dest, err := destination(engine, target)
	if err != nil {
		return err
	}
	if Online(ctx) {
		schema = []any{"online-v1", schema}
	}
	hash := sha256.New()
	if err := json.NewEncoder(hash).Encode([]any{"fusion-plan-v1", engine, dest, data, schema}); err != nil {
		return errors.New("cannot fingerprint this schema")
	}
	id := hex.EncodeToString(hash.Sum(nil))
	if op == "apply" {
		if id != r.expected {
			return ErrStale
		}
		return nil
	}
	if result, ok := out.(*Result); ok {
		result.PlanID = id
		return nil
	}
	_, err = fmt.Fprintln(out, "Plan ID:", id)
	return err
}

type revisionKey struct{}

var ErrRevision = errors.New("the latest revision differs from the expected revision. Inspect history before retrying")

func WithRevision(ctx context.Context, id int64) (context.Context, error) {
	if id < 1 {
		return ctx, errors.New("--expect-revision requires a positive revision number")
	}
	return context.WithValue(ctx, revisionKey{}, id), nil
}

// CheckRevision runs inside the same lock as rollback to protect against
// another deployment advancing the stack after the operator checked history.
func CheckRevision(ctx context.Context, id int64) error {
	if expected, ok := ctx.Value(revisionKey{}).(int64); ok && expected != id {
		return ErrRevision
	}
	return nil
}

type onlineKey struct{}

func WithOnline(ctx context.Context) context.Context {
	return context.WithValue(ctx, onlineKey{}, true)
}
func Online(ctx context.Context) bool { return ctx.Value(onlineKey{}) == true }
