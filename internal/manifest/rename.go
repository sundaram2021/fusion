package manifest

import (
	"errors"
	"regexp"
	"strings"

	"gopkg.in/yaml.v2"
)

// Rename is a single explicit, reversible column name change. It carries no SQL.
type Rename struct{ Table, From, To string }

var simpleName = regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_]{0,62}$")

func (r Rename) Valid() bool {
	return simpleName.MatchString(r.Table) && simpleName.MatchString(r.From) &&
		simpleName.MatchString(r.To) && !strings.EqualFold(r.From, r.To)
}

var errRename = errors.New("use one renamed_from with distinct simple column names and remove the old column from the manifest")

// Previous reconstructs the expected pre-rename manifest. The caller must
// compare that entire schema to the actual catalog before issuing any DDL.
// Existing scalar defaults are opaque. Only column names and explicit index
// references are changed, never expressions, constraint names or raw SQL.
func Previous(data []byte) (*Rename, []byte, error) {
	var doc map[any]any
	if err := yaml.UnmarshalStrict(data, &doc); err != nil {
		return nil, nil, yamlError(err)
	}
	spec, _ := doc["spec"].(map[any]any)
	tables, _ := spec["tables"].([]any)
	var rename *Rename
	for _, v := range tables {
		table, _ := v.(map[any]any)
		cols, _ := table["columns"].([]any)
		for _, c := range cols {
			column, _ := c.(map[any]any)
			from, found := column["renamed_from"]
			if !found {
				continue
			}
			if rename != nil {
				return nil, nil, errRename
			}
			rename = &Rename{}
			rename.Table, _ = table["name"].(string)
			rename.To, _ = column["name"].(string)
			rename.From, _ = from.(string)
			if !rename.Valid() {
				return nil, nil, errRename
			}
			for _, v := range cols {
				other, _ := v.(map[any]any)
				name, _ := other["name"].(string)
				if strings.EqualFold(name, rename.From) {
					return nil, nil, errRename
				}
			}
			// MySQL names an inline unique index after its original column.
			engine, _ := doc["database"].(string)
			if column["unique"] == true && strings.EqualFold(strings.TrimSpace(engine), "mysql") {
				return nil, nil, errors.New("use an explicit MySQL unique index with the original index name when renaming its column")
			}
			column["name"] = rename.From
			delete(column, "renamed_from")
			indexes, _ := table["indexes"].([]any)
			for _, v := range indexes {
				index, _ := v.(map[any]any)
				names, _ := index["columns"].([]any)
				for i, n := range names {
					if n == rename.To {
						names[i] = rename.From
					}
				}
			}
		}
	}
	if rename == nil {
		return nil, nil, nil
	}
	previous, err := yaml.Marshal(doc)
	if err != nil {
		return nil, nil, errRename
	}
	return rename, previous, nil
}
