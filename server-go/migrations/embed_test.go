package migrations

import (
	"regexp"
	"sort"
	"testing"
)

var migrationName = regexp.MustCompile(`^\d+_[A-Za-z0-9_]+\.sql$`)

func names(t *testing.T) []string {
	t.Helper()
	entries, err := Files.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, entry := range entries {
		out = append(out, entry.Name())
	}
	sort.Strings(out)
	return out
}

func TestEveryMigrationIsNamedByVersionAndDescription(t *testing.T) {
	all := names(t)
	if len(all) == 0 {
		t.Fatal("no migrations are embedded")
	}
	for _, name := range all {
		if !migrationName.MatchString(name) {
			t.Errorf("%s is not <version>_<description>.sql", name)
		}
	}
}
