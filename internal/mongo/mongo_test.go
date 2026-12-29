package mongo

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sundaram2021/fusionDB/internal/report"

	"go.mongodb.org/mongo-driver/v2/bson"
	driver "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func example(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../examples/mongo.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPlanAndGuards(t *testing.T) {
	base := example(t)
	want, err := desired([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	steps, blocked := plan(schema{}, want)
	if len(steps) != 2 || len(blocked) > 0 || steps[1].Action != addIndex {
		t.Fatalf("%+v %+v", steps, blocked)
	}
	for _, tc := range [][2]string{{"customer:", "$bad:"}, {"Decimal", "NotAType"}, {"orders", "_fusion_revisions"}, {"customer, reference", "customer, invalid"}, {"type: Decimal", "type: Decimal, default: 10"}} {
		if _, err := desired([]byte(strings.Replace(base, tc[0], tc[1], 1))); err == nil {
			t.Errorf("accepted %s", tc[1])
		}
	}
	for _, url := range []string{"mongodb://user:password@localhost", "mongodb://localhost/admin", "mongodb://localhost/local", "mongodb://localhost/config"} {
		if _, err := databaseName(url); err == nil || strings.Contains(err.Error(), "password") {
			t.Errorf("unsafe URL error %v", err)
		}
	}
	var out bytes.Buffer
	if err := Run(context.Background(), "apply", []byte(base), "mongodb://localhost/example", false, &out); err == nil {
		t.Fatal("write allowed without --yes")
	}
}

func TestMongoLifecycle(t *testing.T) {
	uri := os.Getenv("FUSION_TEST_MONGODB")
	if uri == "" {
		t.Skip("set FUSION_TEST_MONGODB to a local MongoDB server")
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "mongodb" || (u.Hostname() != "127.0.0.1" && u.Hostname() != "localhost") || u.RawQuery != "" || u.User != nil || strings.Contains(u.Host, ",") {
		t.Fatal("use a single local MongoDB URL without options or credentials")
	}
	name := "fusion_test_" + bson.NewObjectID().Hex()
	u.Path = "/" + name
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	client, err := driver.Connect(options.Client().ApplyURI(uri).SetServerSelectionTimeout(3 * time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Disconnect(context.Background())
	db := client.Database(name)
	defer db.Drop(context.Background())
	run := func(op, input string) error {
		t.Helper()
		var out bytes.Buffer
		err := Run(ctx, op, []byte(input), u.String(), true, &out)
		t.Logf("%s: %s %v", op, out.String(), err)
		return err
	}
	ok := func(op, input string) {
		t.Helper()
		if err := run(op, input); err != nil {
			t.Fatal(err)
		}
	}
	base := example(t)
	ok("history", "")
	ok("plan", base)
	ok("diff", base)
	if !errors.Is(run("drift", base), ErrDrift) {
		t.Fatal("initial drift missed")
	}
	if c, e := db.ListCollectionNames(ctx, bson.D{}); e != nil || len(c) > 0 {
		t.Fatalf("read-only operations wrote to the database: %v %v", c, e)
	}
	review := report.New("plan")
	doc := []byte(base)
	if err := Run(context.Background(), "plan", doc, u.String(), false, review); err != nil || review.PlanID == "" {
		t.Fatalf("plan: %+v %v", review, err)
	}
	approved, err := report.WithReview(context.Background(), review.PlanID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(approved, "apply", append(doc, '\n'), u.String(), true, report.New("apply")); !errors.Is(err, report.ErrStale) {
		t.Fatalf("accepted altered manifest: %v", err)
	}
	if err := Run(approved, "apply", doc, u.String(), true, report.New("apply")); err != nil {
		t.Fatal(err)
	}
	if err := Run(approved, "apply", doc, u.String(), true, report.New("apply")); !errors.Is(err, report.ErrStale) {
		t.Fatal("approved plan should be stale after apply", err)
	}
	rollbackCtx, err := report.WithRevision(context.Background(), 999)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(rollbackCtx, "rollback", nil, u.String(), true, report.New("rollback")); !errors.Is(err, report.ErrRevision) {
		t.Fatal("rolled back unexpected revision", err)
	}
	ok("apply", base)
	ok("drift", base)
	orders := db.Collection("orders")
	if _, err := orders.InsertOne(ctx, bson.M{"customer": 3}); err == nil {
		t.Fatal("validator not installed")
	}
	if _, err := orders.InsertOne(ctx, bson.M{"customer": "x", "reference": "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := orders.InsertOne(ctx, bson.M{"customer": "x", "reference": "a"}); !driver.IsDuplicateKeyError(err) {
		t.Fatalf("expected unique index: %v", err)
	}
	if err := run("rollback", ""); err == nil || !strings.Contains(err.Error(), "populated") {
		t.Fatalf("rollback guard failed: %v", err)
	}
	if err := run("apply", strings.Replace(base, "Decimal", "Double", 1)); err == nil {
		t.Fatal("changed a field type")
	}
	add := strings.Replace(base, "      indexes:", "        - note: {type: String}\n      indexes:", 1)
	if err := run("apply", strings.Replace(add, "note: {type: String}", "note: {type: String, required: true}", 1)); err == nil {
		t.Fatal("validator accepted incompatible existing rows")
	}
	ok("apply", add)
	ok("history", "")
	ok("drift", add)
	required := strings.Replace(add, "note: {type: String}", "note: {type: String, required: true}", 1)
	blocked := report.New("plan")
	if err := Run(ctx, "plan", []byte(required), u.String(), false, blocked); err != nil || len(blocked.Blocked) == 0 || blocked.PlanID != "" {
		t.Fatal("preflight missed missing field", err, blocked)
	}
	bf := Backfill{Collection: "orders", From: "reference", To: "note"}
	preview := report.New("backfill")
	if err := bf.Run(ctx, u.String(), false, preview); err != nil || preview.Documents == nil || *preview.Documents != 1 || preview.PlanID == "" {
		t.Fatal(err, preview)
	}
	if err := bf.Run(ctx, u.String(), true, preview); err == nil {
		t.Fatal("unreviewed backfill")
	}
	accepted, err := report.WithReview(ctx, preview.PlanID, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := bf.Run(accepted, u.String(), true, report.New("backfill")); err != nil {
		t.Fatal(err)
	}
	if err := bf.Run(accepted, u.String(), true, report.New("backfill")); !errors.Is(err, report.ErrStale) {
		t.Fatal("replayed stale approval", err)
	}
	retry := report.New("backfill")
	if err := bf.Run(ctx, u.String(), false, retry); err != nil || retry.Documents == nil || *retry.Documents != 0 {
		t.Fatal(err, retry)
	}
	if n, err := orders.CountDocuments(ctx, bson.M{"reference": "a", "note": "a"}); err != nil || n != 1 {
		t.Fatal("backfill lost data", err)
	}
	// Stop after a bounded batch and resume without overwriting prior work.
	for _, v := range []string{"one", "two", "three", "four", "five"} {
		if _, err := orders.InsertOne(ctx, bson.M{"customer": "batch", "reference": v}); err != nil {
			t.Fatal(err)
		}
	}
	chunk := bf
	chunk.BatchSize, chunk.MaxBatches = 2, 1
	for _, left := range []int64{3, 1, 0} {
		plan := report.New("backfill")
		if err := chunk.Run(ctx, u.String(), false, plan); err != nil {
			t.Fatal(err)
		}
		approve, err := report.WithReview(ctx, plan.PlanID, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := bf.Run(approve, u.String(), true, report.New("backfill")); !errors.Is(err, report.ErrStale) {
			t.Fatal(err)
		}
		res := report.New("backfill")
		if err := chunk.Run(approve, u.String(), true, res); err != nil || res.Remaining == nil || *res.Remaining != left || res.Batches != 1 || (res.Status == "partial") != (left > 0) {
			t.Fatal(res, err)
		}
	}
	if n, err := orders.CountDocuments(ctx, bson.M{"customer": "batch", "$expr": bson.M{"$eq": bson.A{"$reference", "$note"}}}); err != nil || n != 5 {
		t.Fatal(n, err)
	}
	if _, err := orders.DeleteMany(ctx, bson.M{"customer": "batch"}); err != nil {
		t.Fatal(err)
	}
	ok("apply", required)
	ok("drift", required)
	if _, err := orders.InsertOne(ctx, bson.M{"customer": "x", "reference": "b"}); err == nil {
		t.Fatal("required validator ineffective")
	}
	ok("rollback", "")
	ok("drift", add)
	if _, err := orders.UpdateOne(ctx, bson.D{}, bson.M{"$set": bson.M{"note": "conflict"}}); err != nil {
		t.Fatal(err)
	}
	if err := bf.Run(ctx, u.String(), false, report.New("backfill")); err == nil {
		t.Fatal("accepted conflicting destination")
	}
	if _, err := orders.UpdateOne(ctx, bson.D{}, bson.M{"$unset": bson.M{"note": ""}}); err != nil {
		t.Fatal(err)
	}
	if _, err := orders.UpdateOne(ctx, bson.D{}, bson.M{"$set": bson.M{"note": 123}}); err == nil {
		t.Fatal("added field validator was skipped")
	}
	ok("rollback", "")
	ok("drift", base)
	if _, err := orders.InsertOne(ctx, bson.M{"customer": "x", "reference": "b"}); err != nil {
		t.Fatal(err)
	}
	fail := add + "        - {name: bad_unique, fields: [customer], unique: true}\n"
	if err := run("apply", fail); err == nil {
		t.Fatal("accepted duplicate keys")
	}
	ok("history", "")
	if !errors.Is(run("drift", base), ErrDrift) {
		t.Fatal("unfinished change ignored")
	}
	ok("rollback", "")
	ok("drift", base)
	if n, err := orders.CountDocuments(ctx, bson.D{}); err != nil || n != 2 {
		t.Fatal("documents were lost")
	}
	if _, err := orders.DeleteMany(ctx, bson.D{}); err != nil {
		t.Fatal(err)
	}
	if _, err := orders.Indexes().CreateOne(ctx, driver.IndexModel{Keys: bson.D{{Key: "customer", Value: 1}}, Options: options.Index().SetName("external")}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(run("drift", base), ErrDrift) || !errors.Is(run("rollback", ""), changed) {
		t.Fatal("schema drift guard failed")
	}
	if err := orders.Indexes().DropOne(ctx, "external"); err != nil {
		t.Fatal(err)
	}
	ok("rollback", "")
	if names, err := db.ListCollectionNames(ctx, bson.D{}); err != nil || len(names) != 2 {
		t.Fatalf("expected journal and archived collection, got %v %v", names, err)
	}
	if err := run("rollback", ""); err == nil {
		t.Fatal("rolled back empty history")
	}

	// A collection that predates Fusion survives rollback, even if it started
	// without a validator. Only the new index and validation rules are removed.
	if _, err := orders.InsertOne(ctx, bson.M{"customer": "a", "reference": "x"}); err != nil {
		t.Fatal(err)
	}
	release, err := lock(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if err := run("apply", base); err == nil || !strings.Contains(err.Error(), "lease") {
		t.Fatalf("concurrent migration allowed: %v", err)
	}
	release()
	ok("apply", base)
	if _, err := orders.InsertOne(ctx, bson.M{"customer": 0}); err == nil {
		t.Fatal("validator not installed on existing collection")
	}
	ok("rollback", "")
	if _, err := orders.InsertOne(ctx, bson.M{"customer": 0}); err != nil {
		t.Fatal("original validator not restored")
	}
	if n, err := orders.CountDocuments(ctx, bson.D{}); err != nil || n != 2 {
		t.Fatal("expected both documents in original collection")
	}
}
