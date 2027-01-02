package inpaths

import (
	"errors"
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
)

func TestEnabled(t *testing.T) {
	for _, tc := range []struct {
		name    string
		flag    bool
		setting string
		err     error
		want    bool
	}{
		{"both off", false, "", nil, false},
		{"setting false", false, "false", nil, false},
		{"setting on", false, "true", nil, true},
		{"flag on", true, "", nil, true},
		{"both on", true, "true", nil, true},
		{"read error", false, "true", errors.New("db closed"), false},
	} {
		got := Enabled(tc.flag, func(key string) (string, error) {
			if key != config.CFG_KEY_INPATHS {
				t.Errorf("%s: read key %q", tc.name, key)
			}
			return tc.setting, tc.err
		})
		if got != tc.want {
			t.Errorf("%s: Enabled = %v, want %v", tc.name, got, tc.want)
		}
	}
}
