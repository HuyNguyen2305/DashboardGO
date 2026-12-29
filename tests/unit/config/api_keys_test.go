package config_test

import (
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"dashboardgo/internal/config"
)

func TestLoadAPIKeys(t *testing.T) {
	a, b := strings.Repeat("ab", 32), strings.Repeat("CD", 32)
	cases := []struct {
		name, value string
		want        []string // names, when valid
		wantErr     string
	}{
		{"two callers", " website:" + a + " , ops-1:" + b + ",", []string{"website", "ops-1"}, ""},
		{"empty", "", nil, "API_KEYS is required"},
		{"only commas", " , ,", nil, "API_KEYS is required"},
		{"a key instead of its hash", "website:s3cret-key", nil, "API_KEYS: entry 1 must be name:hash"},
		{"short hash", "x:" + a + ",website:abcd", nil, "API_KEYS: entry 2 must be name:hash"},
		{"no name", ":" + a, nil, "API_KEYS: entry 1 must be name:hash"},
		{"bad name", "my site:" + a, nil, "API_KEYS: entry 1 must be name:hash"},
		{"hash of an empty key", "x:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", nil, "API_KEYS: entry 1 was made from an empty key"},
		{"repeated name", "x:" + a + ",x:" + b, nil, "API_KEYS: entry 2 repeats"},
		{"repeated key", "x:" + a + ",y:" + strings.ToUpper(a), nil, "API_KEYS: entry 2 repeats"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, map[string]string{"DATABASE_URL": "postgres://localhost/db", "API_KEYS": tc.value})
			cfg, err := config.Load()
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.NotContains(t, err.Error(), "s3cret-key")
				return
			}
			require.NoError(t, err)
			var names []string
			for _, n := range cfg.APIKeys {
				names = append(names, n)
			}
			assert.ElementsMatch(t, tc.want, names)
			assert.Equal(t, "website", cfg.APIKeys[[sha256.Size]byte([]byte(strings.Repeat("\xab", 32)))])
		})
	}
}

func TestLoadNeedsAKeyForReportsGO(t *testing.T) {
	setEnv(t, map[string]string{"DATABASE_URL": "postgres://localhost/db", "REPORTS_API_URL": "http://reports.test"})
	_, err := config.Load()
	require.ErrorContains(t, err, "REPORTS_API_KEY is required when REPORTS_API_URL is set")
}
