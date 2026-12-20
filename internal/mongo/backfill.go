package mongo

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/sundaram2021/fusionDB/internal/report"
	"go.mongodb.org/mongo-driver/v2/bson"
	driver "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Backfill stages a document migration by copying, never unsetting, a field.
// Existing destination values cannot be overwritten, even on retries.
type Backfill struct {
	Collection string
	From       string
	To         string
}

func (b Backfill) Run(ctx context.Context, target string, yes bool, out io.Writer) error {
	if !valid(b.Collection) || !valid(b.From) || !valid(b.To) || b.From == b.To || b.From == "_id" || b.To == "_id" {
		return errors.New("choose a collection and two distinct top-level fields other than _id")
	}
	op := "plan"
	if yes {
		if !report.Approved(ctx) {
			return errors.New("backfill writes require the reviewed --expect-plan")
		}
		op = "apply"
	} else if report.Approved(ctx) {
		return errors.New("backfill writes require --yes")
	}
	return run(ctx, op, nil, target, yes, out, &b)
}

func (b Backfill) copy(ctx context.Context, db *driver.Database, live schema, rev *revision, op, target string, out io.Writer) error {
	c, ok := live[b.Collection]
	src, dst := c.Fields[b.From], c.Fields[b.To]
	if !ok || c.Unsupported || src.Type == "" || src.Type != dst.Type || dst.Required {
		return errors.New("declare matching field types and an optional destination in the live validator first")
	}
	if rev != nil && rev.Pending {
		return errors.New("resolve the pending MongoDB revision before backfill")
	}
	for _, idx := range c.Indexes {
		for _, f := range idx.Fields {
			if f == b.To && idx.Unique {
				return errors.New("backfill before adding a unique destination index")
			}
		}
	}
	coll := db.Collection(b.Collection)
	// Existing invalid documents and conflicting copies require explicit
	// reconciliation before a bulk write. Never return document values.
	invalid := bson.M{"$nor": bson.A{validator(c.Fields)}}
	conflict := bson.M{b.From: bson.M{"$exists": true}, b.To: bson.M{"$exists": true}, "$expr": bson.M{"$ne": bson.A{"$" + b.From, "$" + b.To}}}
	missing := bson.M{b.From: bson.M{"$exists": true}, b.To: bson.M{"$exists": false}}
	count := func() (int64, error) {
		bad, err := coll.CountDocuments(ctx, bson.M{"$or": bson.A{invalid, conflict}}, options.Count().SetLimit(1))
		if err != nil {
			return 0, safe(err)
		}
		if bad > 0 {
			return 0, errors.New("conflicting destination or document outside the validator. Reconcile before retrying")
		}
		n, err := coll.CountDocuments(ctx, missing)
		if err != nil {
			return 0, safe(err)
		}
		return n, nil
	}
	n, err := count()
	if err != nil {
		return err
	}
	if result, ok := out.(*report.Result); ok {
		result.Documents = &n
	}
	if n > 0 {
		report.Add(out, "copy field", b.Collection+"."+b.From+" to "+b.To)
	}
	fmt.Fprintf(out, "Copy %s.%s to %s in %d document(s)\n", b.Collection, b.From, b.To, n)
	if err := report.Review(ctx, out, op, "mongodb", target, nil, []any{"backfill", live, b, n}, false); err != nil {
		return err
	}
	if op == "plan" || n == 0 {
		return nil
	}
	update := driver.Pipeline{bson.D{{Key: "$set", Value: bson.M{b.To: "$" + b.From}}}}
	res, err := coll.UpdateMany(ctx, missing, update)
	if err != nil {
		return fmt.Errorf("backfill may be partial. Preview again before resuming: %w", safe(err))
	}
	left, err := count()
	if err != nil {
		return err
	}
	if left != 0 || res.ModifiedCount != n {
		return errors.New("document set changed. Pause writers and preview again")
	}
	fmt.Fprintln(out, "Backfill verified. Original fields retained")
	return nil
}
