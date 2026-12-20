package manifest

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestExplicitRename(t *testing.T) {
	doc, err := os.ReadFile("../../examples/shop-v3.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(doc); err != nil {
		t.Fatal(err)
	}
	r, previous, err := Previous(doc)
	if err != nil || r.Table != "orders" || r.From != "reference" || r.To != "tracking_code" {
		t.Fatal(r, err)
	}
	want, err := os.ReadFile("../../examples/shop-v2.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := Diff(previous, want, &output); err != nil || output.String() != "No manifest changes\n" {
		t.Fatal(err, output.String())
	}
	for _, name := range []string{"ID", "tracking_code", "'bad token'", "''", "null", "[a,b]", "'x; DROP TABLE t'"} {
		if err := Validate([]byte(strings.Replace(string(doc), "renamed_from: reference", "renamed_from: "+name, 1))); err == nil {
			t.Errorf("accepted invalid source %q", name)
		}
	}
	if err := Validate([]byte(strings.Replace(string(doc), "name: id", "name: id, renamed_from: another", 1))); err == nil {
		t.Fatal("accepted multiple renames")
	}
}
