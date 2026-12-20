package mongo

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	driver "go.mongodb.org/mongo-driver/v2/mongo"
)

const journal = "_fusion_revisions"
const archive = "_fusion_archive_"

// Use the inline maps to detect features we cannot reproduce. Unknown rules
// must block writes, otherwise collMod could silently erase those rules.
func readFields(raw bson.Raw) (map[string]field, bool) {
	var opts struct {
		Level     string         `bson:"validationLevel"`
		Action    string         `bson:"validationAction"`
		Extra     map[string]any `bson:",inline"`
		Validator struct {
			Extra  map[string]any `bson:",inline"`
			Schema *struct {
				Type       string `bson:"bsonType"`
				Required   []string
				Properties map[string]struct {
					Type  string         `bson:"bsonType"`
					Extra map[string]any `bson:",inline"`
				}
				Extra map[string]any `bson:",inline"`
			} `bson:"$jsonSchema"`
		}
	}
	fields := map[string]field{}
	if bson.Unmarshal(raw, &opts) != nil || len(opts.Extra) > 0 || len(opts.Validator.Extra) > 0 ||
		(opts.Level != "" && opts.Level != "strict") || (opts.Action != "" && opts.Action != "error") {
		return nil, false
	}
	s := opts.Validator.Schema
	if s == nil {
		return fields, true
	}
	if s.Type != "object" || len(s.Extra) > 0 || len(s.Properties) == 0 {
		return nil, false
	}
	for k, v := range s.Properties {
		if !valid(k) || len(v.Extra) > 0 || v.Type == "" || types[strings.ToLower(v.Type)] != v.Type {
			return nil, false
		}
		fields[k] = field{v.Type, false}
	}
	for _, name := range s.Required {
		f, ok := fields[name]
		if !ok || f.Required {
			return nil, false
		}
		f.Required = true
		fields[name] = f
	}
	return fields, true
}

func inspect(ctx context.Context, db *driver.Database) (schema, error) {
	specs, err := db.ListCollectionSpecifications(ctx, bson.D{})
	if err != nil {
		return nil, safe(err)
	}
	result := schema{}
	for _, s := range specs {
		if s.Name == journal || strings.HasPrefix(s.Name, archive) || strings.HasPrefix(s.Name, "system.") {
			continue
		}
		if !valid(s.Name) {
			return nil, errors.New("unsupported collection name in target")
		}
		fields, ok := readFields(s.Options)
		if !ok || s.Type != "collection" || s.ReadOnly || s.UUID == nil {
			result[s.Name] = collection{Unsupported: true}
			continue
		}
		c := collection{UUID: hex.EncodeToString(s.UUID.Data), Fields: fields, Indexes: map[string]index{}}
		cursor, err := db.Collection(s.Name).Indexes().List(ctx)
		if err != nil {
			return nil, safe(err)
		}
		var specs []struct {
			Name    string
			Key     bson.D
			Unique  bool
			Version int            `bson:"v"`
			Extra   map[string]any `bson:",inline"`
		}
		if err := cursor.All(ctx, &specs); err != nil {
			return nil, safe(err)
		}
		for _, idx := range specs {
			if idx.Name == "_id_" {
				continue
			}
			if !valid(idx.Name) || len(idx.Extra) > 0 {
				c.Unsupported = true
				break
			}
			def := index{Unique: idx.Unique}
			for _, key := range idx.Key {
				if !valid(key.Key) || key.Value != int32(1) {
					c.Unsupported = true
					break
				}
				def.Fields = append(def.Fields, key.Key)
			}
			c.Indexes[idx.Name] = def
		}
		result[s.Name] = c
	}
	return result, nil
}
