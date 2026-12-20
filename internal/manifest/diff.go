package manifest

import (
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/sundaram2021/fusionDB/internal/report"
	"gopkg.in/yaml.v2"
)

// Diff compares declared properties, including engine-specific options. It only
// prints paths, since defaults and configuration values may be sensitive.
func Diff(previous, desired []byte, out io.Writer) error {
	before, err := fields(previous)
	if err != nil {
		return fmt.Errorf("previous manifest: %w", err)
	}
	after, err := fields(desired)
	if err != nil {
		return fmt.Errorf("desired manifest: %w", err)
	}
	var changes []string
	for key, old := range before {
		if next, ok := after[key]; !ok {
			changes = append(changes, "- "+key)
		} else if !reflect.DeepEqual(next, old) {
			changes = append(changes, "~ "+key)
		}
	}
	for key := range after {
		if _, ok := before[key]; !ok {
			changes = append(changes, "+ "+key)
		}
	}
	if len(changes) == 0 {
		_, err = fmt.Fprintln(out, "No manifest changes")
	} else {
		sort.Strings(changes)
		names := map[byte]string{'+': "add", '-': "remove", '~': "modify"}
		for _, line := range changes {
			report.Add(out, names[line[0]], line[2:])
		}
		_, err = fmt.Fprintln(out, strings.Join(changes, "\n"))
	}
	return err
}

func fields(data []byte) (map[string]any, error) {
	if err := Validate(data); err != nil {
		return nil, err
	}
	var doc map[any]any
	if err := yaml.UnmarshalStrict(data, &doc); err != nil {
		return nil, yamlError(err)
	}
	values := make(map[string]any)
	var visit func(string, any) error
	visit = func(path string, v any) error {
		// Keep nested defaults opaque so their keys never enter paths.
		if !strings.HasSuffix(path, ".default") {
			switch item := v.(type) {
			case map[any]any:
				if len(item) > 0 {
					for key, val := range item {
						child := fmt.Sprint(key)
						if path != "" {
							child = path + "." + child
						}
						if err := visit(child, val); err != nil {
							return err
						}
					}
					return nil
				}
			case []any:
				if len(item) > 0 {
					seen := map[string]bool{}
					for i, val := range item {
						label := strconv.Itoa(i)
						if obj, ok := val.(map[any]any); ok {
							if name, ok := obj["name"].(string); ok {
								label = strconv.Quote(name)
							}
						}
						if seen[label] {
							return errors.New("duplicate name in list")
						}
						seen[label] = true
						if err := visit(path+"["+label+"]", val); err != nil {
							return err
						}
					}
					return nil
				}
			}
		}
		values[path] = v
		return nil
	}
	return values, visit("", doc)
}
