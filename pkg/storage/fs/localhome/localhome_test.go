package localhome

import (
	"context"
	"reflect"
	"testing"
)

func TestParseConfigVersionsLayout(t *testing.T) {
	c, err := parseConfig(map[string]any{"root": t.TempDir(), "versions_layout": "id"})
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if c.VersionsLayout != "id" {
		t.Fatalf("want versions_layout id, got %q", c.VersionsLayout)
	}
}

func TestNewPassesVersionsLayout(t *testing.T) {
	fs, err := New(context.Background(), map[string]any{"root": t.TempDir(), "versions_layout": "id"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := reflect.ValueOf(fs).Elem().FieldByName("conf").Elem().FieldByName("VersionsLayout").String()
	if got != "id" {
		t.Fatalf("want versions_layout id, got %q", got)
	}
}
