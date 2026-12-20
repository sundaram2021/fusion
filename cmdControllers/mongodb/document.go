package mongodb

import "errors"

// UnmarshalYAML accepts the named fields in the bundled MongoDB manifest,
// e.g. "email: {type: String, required: true}", and the flat controller shape.
func (d *Document) UnmarshalYAML(unmarshal func(interface{}) error) error {
	type plain Document
	var flat plain
	if err := unmarshal(&flat); err == nil && flat.Field != "" {
		*d = Document(flat)
		return nil
	}

	var fields map[string]plain
	if err := unmarshal(&fields); err != nil {
		return err
	}
	if len(fields) != 1 {
		return errors.New("expected one MongoDB field per document entry")
	}
	for name, field := range fields {
		if field.Field != "" {
			return errors.New("unexpected nested field name")
		}
		*d = Document(field)
		d.Field = name
	}
	return nil
}
