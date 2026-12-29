package mongo

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/sundaram2021/fusionDB/cmdControllers/mongodb"
	"github.com/sundaram2021/fusionDB/internal/manifest"
	"go.mongodb.org/mongo-driver/v2/bson"
	"gopkg.in/yaml.v2"
)

type schema map[string]collection

type collection struct {
	UUID        string
	Fields      map[string]field
	Indexes     map[string]index
	Unsupported bool
}

type field struct {
	Type     string
	Required bool
}

type index struct {
	Fields []string
	Unique bool
}

var identifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,62}$`)

func valid(name string) bool {
	return identifier.MatchString(name) && !strings.HasPrefix(strings.ToLower(name), "_fusion_")
}

func sorted[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var types = map[string]string{
	"string": "string", "int": "int", "long": "long", "double": "double", "decimal": "decimal",
	"bool": "bool", "boolean": "bool", "date": "date", "objectid": "objectId", "object": "object", "array": "array", "bindata": "binData",
}

func desired(data []byte) (schema, error) {
	if err := manifest.Validate(data); err != nil {
		return nil, err
	}
	var doc struct {
		Database string
		Spec     mongodb.Database
	}
	if yaml.Unmarshal(data, &doc) != nil || !strings.EqualFold(doc.Database, "mongodb") || !strings.EqualFold(doc.Spec.Engine, "mongodb") {
		return nil, errors.New("MongoDB requires a mongodb manifest and engine")
	}
	want := schema{}
	for _, item := range doc.Spec.Collections {
		if !valid(item.Name) || want[item.Name].Fields != nil {
			return nil, errors.New("invalid, reserved or duplicate MongoDB collection")
		}
		if len(item.Constraints) > 0 || len(item.ForeignKeys) > 0 {
			return nil, errors.New("live MongoDB does not implement check expressions or foreign keys")
		}
		c := collection{Fields: map[string]field{}, Indexes: map[string]index{}}
		for _, doc := range item.Documents {
			typ := types[strings.ToLower(doc.Type)]
			if !valid(doc.Field) || c.Fields[doc.Field].Type != "" || typ == "" || doc.Default != nil {
				return nil, fmt.Errorf("%s has an invalid field, duplicate field, unsupported type or application default", item.Name)
			}
			c.Fields[doc.Field] = field{typ, doc.Required}
		}
		keys := map[string]bool{}
		for _, spec := range item.Indexes {
			k := strings.Join(spec.Fields, ",")
			if !valid(spec.Name) || spec.Name == "_id_" || len(spec.Fields) == 0 || len(spec.Fields) > 32 || c.Indexes[spec.Name].Fields != nil || keys[k] || k == "_id" {
				return nil, fmt.Errorf("invalid or duplicate index in %s", item.Name)
			}
			seen := map[string]bool{}
			for _, f := range spec.Fields {
				if c.Fields[f].Type == "" || seen[f] {
					return nil, fmt.Errorf("unknown or duplicate index field in %s", item.Name)
				}
				seen[f] = true
			}
			keys[k] = true
			c.Indexes[spec.Name] = index{spec.Fields, spec.Unique}
		}
		for _, d := range item.Documents {
			if !d.Unique || d.Field == "_id" {
				continue
			}
			if keys[d.Field] {
				for _, idx := range c.Indexes {
					if len(idx.Fields) == 1 && idx.Fields[0] == d.Field && !idx.Unique {
						return nil, errors.New("conflicting unique index")
					}
				}
				continue
			}
			name := d.Field + "_unique"
			if !valid(name) || c.Indexes[name].Fields != nil {
				return nil, errors.New("use an explicit unique index name")
			}
			c.Indexes[name] = index{[]string{d.Field}, true}
		}
		want[item.Name] = c
	}
	return want, nil
}

func validator(fields map[string]field) bson.M {
	if len(fields) == 0 {
		return bson.M{}
	}
	props := bson.M{}
	var required []string
	for _, name := range sorted(fields) {
		f := fields[name]
		props[name] = bson.M{"bsonType": f.Type}
		if f.Required {
			required = append(required, name)
		}
	}
	desc := bson.M{"bsonType": "object", "properties": props}
	if len(required) > 0 {
		desc["required"] = required
	}
	return bson.M{"$jsonSchema": desc}
}

type change struct{ Action, Name, Index string }

const (
	create   = "create collection"
	extend   = "extend validator"
	addIndex = "create index"
)

func plan(live, want schema) ([]change, []string) {
	var steps []change
	var blocked []string
	for _, name := range sorted(live) {
		c := live[name]
		if _, ok := want[name]; !ok || c.Unsupported {
			blocked = append(blocked, "unexpected or unsupported collection "+name)
		}
	}
	for _, name := range sorted(want) {
		c := want[name]
		prev, exists := live[name]
		if prev.Unsupported {
			continue
		}
		if !exists {
			steps = append(steps, change{create, name, ""})
		} else {
			if prev.UUID != c.UUID && c.UUID != "" {
				blocked = append(blocked, "collection identity changed for "+name)
			}
			ok, tighten := true, false
			for key, f := range prev.Fields {
				next := c.Fields[key]
				if !f.Required && next.Required && next.Type == f.Type {
					tighten = true
					continue
				}
				if next != f {
					ok = false
					break
				}
			}
			if !ok {
				blocked = append(blocked, "existing field changed or removed in "+name)
			} else if tighten || len(prev.Fields) != len(c.Fields) {
				steps = append(steps, change{extend, name, ""})
			}
		}
		for _, k := range sorted(prev.Indexes) {
			if !reflect.DeepEqual(prev.Indexes[k], c.Indexes[k]) {
				blocked = append(blocked, "existing index changed or removed: "+name+"."+k)
			}
		}
		for _, k := range sorted(c.Indexes) {
			if _, ok := prev.Indexes[k]; !ok {
				steps = append(steps, change{addIndex, name, k})
			}
		}
	}
	return steps, blocked
}

// ValidateLive compiles an already validated manifest without opening the target.
func ValidateLive(data []byte) error { _, err := desired(data); return err }
