// Package mongo migrates typed MongoDB collection validators and ascending indexes.
package mongo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/sundaram2021/fusionDB/internal/report"
	"go.mongodb.org/mongo-driver/v2/bson"
	driver "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
	"go.mongodb.org/mongo-driver/v2/mongo/writeconcern"
)

var ErrDrift = errors.New("schema drift detected")
var changed = errors.New("MongoDB schema changed unexpectedly. Inspect the live database and revision before retrying")

// Driver messages can include credentials, document values and duplicate keys.
func safe(err error) error {
	var server driver.CommandError
	if errors.As(err, &server) {
		return fmt.Errorf("MongoDB command failed (code %d)", server.Code)
	}
	return errors.New("MongoDB operation failed. Check connectivity, permissions and target data")
}

func databaseName(target string) (string, error) {
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "mongodb" && u.Scheme != "mongodb+srv") || u.Host == "" || u.Fragment != "" {
		return "", errors.New("expected a MongoDB URL with a database name")
	}
	name := strings.TrimPrefix(u.Path, "/")
	switch strings.ToLower(name) {
	case "admin", "config", "local":
		return "", errors.New("refusing to manage a system database")
	}
	if !valid(name) {
		return "", errors.New("supply an explicit MongoDB database identifier in the URL")
	}
	return name, nil
}

// Run receives a validated manifest for every operation except rollback.
func Run(ctx context.Context, operation string, data []byte, target string, yes bool, out io.Writer) error {
	return run(ctx, operation, data, target, yes, out, nil)
}
func run(ctx context.Context, operation string, data []byte, target string, yes bool, out io.Writer, b *Backfill) error {
	write := operation == "apply" || operation == "rollback"
	if write && !yes {
		return errors.New("MongoDB writes require --yes")
	}
	if !write && operation != "plan" && operation != "diff" && operation != "drift" && operation != "history" {
		return errors.New("unknown MongoDB operation")
	}
	name, err := databaseName(target)
	if err != nil {
		return err
	}
	var want schema
	if b == nil && operation != "rollback" && operation != "history" {
		want, err = desired(data)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	client, err := driver.Connect(options.Client().ApplyURI(target).SetServerSelectionTimeout(5 * time.Second).
		SetReadPreference(readpref.Primary()).SetWriteConcern(writeconcern.Majority()))
	if err != nil {
		return safe(err)
	}
	defer client.Disconnect(context.Background())
	db := client.Database(name)
	if operation == "history" {
		return history(ctx, db, out)
	}
	if write {
		release, err := lock(ctx, db)
		if err != nil {
			return err
		}
		defer release()
	}
	live, err := inspect(ctx, db)
	if err != nil {
		return err
	}
	rev, err := latest(ctx, db)
	if err != nil {
		return err
	}
	if operation == "rollback" {
		return undo(ctx, db, live, rev, out)
	}
	if b != nil {
		return b.copy(ctx, db, live, rev, operation, target, out)
	}
	steps, blocked := plan(live, want)
	if rev != nil && rev.Pending {
		blocked = append(blocked, "unfinished migration. Review and roll back before applying more changes")
	}
	if len(blocked) == 0 && (operation == "plan" || write) {
		// Existing documents also have to satisfy new rules. MongoDB normally
		// checks only future inserts and updates when installing a validator.
		for _, s := range steps {
			if s.Action == extend {
				bad, err := db.Collection(s.Name).CountDocuments(ctx, bson.M{"$nor": bson.A{validator(want[s.Name].Fields)}}, options.Count().SetLimit(1))
				if err != nil {
					return safe(err)
				}
				if bad != 0 {
					blocked = append(blocked, fmt.Sprintf("existing documents in %s fail the new validator", s.Name))
				}
			}
		}
	}
	for _, s := range steps {
		line := s.Action + " " + s.Name
		if s.Index != "" {
			line += "." + s.Index
		}
		report.Add(out, s.Action, strings.TrimPrefix(line, s.Action+" "))
		fmt.Fprintln(out, "+ "+line)
	}
	for _, msg := range blocked {
		report.Block(out, msg)
		fmt.Fprintln(out, "! blocked: "+msg)
	}
	if err := report.Review(ctx, out, operation, "mongodb", target, data, live, len(blocked) > 0); err != nil {
		return err
	}
	if len(steps)+len(blocked) == 0 {
		fmt.Fprintln(out, "No schema changes")
		return nil
	}
	if operation == "drift" {
		return ErrDrift
	}
	if !write {
		return nil
	}
	if len(blocked) != 0 {
		return errors.New("incompatible changes. No schema changes applied")
	}

	// ObjectIDs from separate CLI processes are not ordered within a second.
	id := int64(1)
	if rev != nil {
		id = rev.ID + 1
	}
	rev = &revision{ID: id, Before: live, After: live, Pending: true}
	if _, err := db.Collection(journal).InsertOne(ctx, rev); err != nil {
		return safe(err)
	}
	for _, s := range steps {
		if err := execute(ctx, db, s, want, false); err != nil {
			return fmt.Errorf("migration interrupted. Review and use rollback: %w", err)
		}
		if err := checkpoint(ctx, db, rev, s, want, false); err != nil {
			return err
		}
	}
	if next, b := plan(rev.After, want); len(next)+len(b) != 0 {
		return changed
	}
	rev.Pending = false
	if err := save(ctx, db, rev); err != nil {
		return err
	}
	fmt.Fprintln(out, "MongoDB migration recorded")
	return nil
}

func execute(ctx context.Context, db *driver.Database, s change, target schema, reverse bool) error {
	c := target[s.Name]
	var err error
	switch s.Action {
	case create:
		if reverse {
			// Archive via rename, never drop. A concurrent insert in the time
			// between the emptiness check and the rename remains recoverable.
			backup := archive + bson.NewObjectID().Hex() + "_" + s.Name
			err = db.Client().Database("admin").RunCommand(ctx, bson.D{
				{Key: "renameCollection", Value: db.Name() + "." + s.Name},
				{Key: "to", Value: db.Name() + "." + backup},
				{Key: "dropTarget", Value: false},
			}).Err()
		} else {
			err = db.CreateCollection(ctx, s.Name, options.CreateCollection().SetValidator(validator(c.Fields)))
		}
	case extend:
		err = db.RunCommand(ctx, bson.D{
			{Key: "collMod", Value: s.Name},
			{Key: "validator", Value: validator(c.Fields)},
			{Key: "validationAction", Value: "error"},
			{Key: "validationLevel", Value: "strict"},
		}).Err()
	case addIndex:
		view := db.Collection(s.Name).Indexes()
		if reverse {
			err = view.DropOne(ctx, s.Index)
		} else {
			i := c.Indexes[s.Index]
			var keys bson.D
			for _, f := range i.Fields {
				keys = append(keys, bson.E{Key: f, Value: 1})
			}
			_, err = view.CreateOne(ctx, driver.IndexModel{Keys: keys, Options: options.Index().SetName(s.Index).SetUnique(i.Unique)})
		}
	default:
		return errors.New("unknown schema operation")
	}
	if err != nil {
		return safe(err)
	}
	return nil
}

// DDL cannot be wrapped in a single transaction on a standalone server.
// Persist checkpoints so a partially successful sequence can be reversed.
type revision struct {
	ID      int64 `bson:"_id"`
	Before  schema
	After   schema
	Pending bool
}

func latest(ctx context.Context, db *driver.Database) (*revision, error) {
	var r revision
	err := db.Collection(journal).FindOne(ctx, bson.M{"_id": bson.M{"$type": "long"}}, options.FindOne().SetSort(bson.D{{Key: "_id", Value: -1}})).Decode(&r)
	if errors.Is(err, driver.ErrNoDocuments) {
		return nil, nil
	}
	if err != nil {
		return nil, safe(err)
	}
	if r.Before == nil || r.After == nil {
		return nil, errors.New("invalid MongoDB revision")
	}
	return &r, nil
}

func save(ctx context.Context, db *driver.Database, r *revision) error {
	res, err := db.Collection(journal).ReplaceOne(ctx, bson.M{"_id": r.ID}, r)
	if err != nil {
		return safe(err)
	}
	if res.MatchedCount != 1 {
		return changed
	}
	return nil
}

func checkpoint(ctx context.Context, db *driver.Database, r *revision, s change, target schema, reverse bool) error {
	actual, err := inspect(ctx, db)
	if err != nil {
		return err
	}
	// Never adopt a concurrent schema edit into Fusion's rollback journal.
	before, after := r.After, actual
	if reverse {
		before, after = actual, r.After
	}
	delta, blocked := plan(before, after)
	if len(blocked) > 0 || len(delta) != 1 || delta[0] != s {
		return changed
	}
	if s.Action == addIndex {
		if !reflect.DeepEqual(actual[s.Name].Indexes[s.Index], target[s.Name].Indexes[s.Index]) {
			return changed
		}
	} else if !reflect.DeepEqual(actual[s.Name].Fields, target[s.Name].Fields) {
		return changed
	}
	r.After = actual
	return save(ctx, db, r)
}

func undo(ctx context.Context, db *driver.Database, live schema, r *revision, out io.Writer) error {
	if r == nil {
		return errors.New("no MongoDB migration to roll back")
	}
	if err := report.CheckRevision(ctx, r.ID); err != nil {
		return err
	}
	if !reflect.DeepEqual(live, r.After) {
		return changed
	}
	steps, blocked := plan(r.Before, r.After)
	if len(blocked) != 0 {
		return changed
	}
	for _, s := range steps {
		if s.Action == create {
			n, err := db.Collection(s.Name).CountDocuments(ctx, bson.D{}, options.Count().SetLimit(1))
			if err != nil {
				return safe(err)
			}
			if n > 0 {
				return fmt.Errorf("rollback refused for populated collection %s", s.Name)
			}
		}
	}
	r.Pending = true
	if err := save(ctx, db, r); err != nil {
		return err
	}
	for i := len(steps) - 1; i >= 0; i-- {
		if err := execute(ctx, db, steps[i], r.Before, true); err != nil {
			return err
		}
		if err := checkpoint(ctx, db, r, steps[i], r.Before, true); err != nil {
			return err
		}
	}
	if !reflect.DeepEqual(r.Before, r.After) {
		return changed
	}
	res, err := db.Collection(journal).DeleteOne(ctx, bson.M{"_id": r.ID})
	if err != nil {
		return safe(err)
	}
	if res.DeletedCount != 1 {
		return changed
	}
	fmt.Fprintln(out, "Rolled back MongoDB migration")
	return nil
}

// One Fusion writer per database. The lease outlives Run's operation deadline.
func lock(ctx context.Context, db *driver.Database) (func(), error) {
	c := db.Collection(journal)
	token := bson.NewObjectID()
	_, err := c.UpdateOne(ctx, bson.M{"_id": "lock", "expires": bson.M{"$lt": time.Now()}},
		bson.M{"$set": bson.M{"token": token, "expires": time.Now().Add(2 * time.Minute)}}, options.UpdateOne().SetUpsert(true))
	if driver.IsDuplicateKeyError(err) {
		return nil, errors.New("another Fusion migration holds the MongoDB lease")
	}
	if err != nil {
		return nil, safe(err)
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = c.DeleteOne(ctx, bson.M{"_id": "lock", "token": token})
	}, nil
}

func history(ctx context.Context, db *driver.Database, out io.Writer) error {
	cursor, err := db.Collection(journal).Find(ctx, bson.M{"_id": bson.M{"$type": "long"}}, options.Find().SetSort(bson.D{{Key: "_id", Value: -1}}).SetLimit(50))
	if err != nil {
		return safe(err)
	}
	defer cursor.Close(ctx)
	var entries []report.Revision
	for cursor.Next(ctx) {
		var rev revision
		if err := cursor.Decode(&rev); err != nil {
			return safe(err)
		}
		if rev.Before == nil || rev.After == nil {
			return changed
		}
		steps, blocked := plan(rev.Before, rev.After)
		if len(blocked) > 0 {
			return changed
		}
		state := "applied"
		if rev.Pending {
			state = "pending"
		}
		entries = append(entries, report.Revision{ID: rev.ID, State: state, Steps: len(steps)})
	}
	if err := cursor.Err(); err != nil {
		return safe(err)
	}
	return report.History(out, entries)
}
