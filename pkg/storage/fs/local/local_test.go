package local

import (
	"context"
	"reflect"
	"testing"

	"github.com/cs3org/reva/v3/pkg/utils/cfg"
)

func TestConfigVersionsLayout(t *testing.T) {
	var c config
	if err := cfg.Decode(map[string]any{"root": t.TempDir(), "versions_layout": "id"}, &c); err != nil {
		t.Fatalf("cfg.Decode: %v", err)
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
