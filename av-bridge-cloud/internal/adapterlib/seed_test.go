package adapterlib

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// migrationSeedIDs reads the adapter ids migration 0085 seeds existing
// customers with: the quoted strings between its seed:begin and seed:end
// markers.
func migrationSeedIDs(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "db", "migrations", "0085_adapter_library.sql"))
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	sql := string(b)
	start := strings.Index(sql, "-- seed:begin")
	end := strings.Index(sql, "-- seed:end")
	if start < 0 || end < start {
		t.Fatal("seed markers not found in 0085_adapter_library.sql")
	}
	var ids []string
	for _, m := range regexp.MustCompile(`'([a-z][a-z0-9_]*)'`).FindAllStringSubmatch(sql[start:end], -1) {
		ids = append(ids, m[1])
	}
	return ids
}

// TestMigrationSeedMatchesCatalogue pins the migration's seed list to the
// adapters that existed when it was written: every catalogue protocol and
// integration at that commit, no more, no fewer. Existing customers keep
// everything they had; adapters added later must start off, so a new
// adapter goes in addedAfterMigration, never into the migration.
func TestMigrationSeedMatchesCatalogue(t *testing.T) {
	seed := migrationSeedIDs(t)
	sortedSeed := slices.Clone(seed)
	slices.Sort(sortedSeed)
	if len(slices.Compact(slices.Clone(sortedSeed))) != len(seed) {
		t.Fatalf("seed list has duplicates: %v", seed)
	}
	want := slices.Clone(knownAtMigration)
	slices.Sort(want)
	if !slices.Equal(sortedSeed, want) {
		t.Fatalf("migration seed %v\nwant %v", sortedSeed, want)
	}
	// Every id known at migration time must still be a real adapter.
	for _, id := range knownAtMigration {
		if !IsKnown(id) {
			t.Errorf("seeded adapter %q is no longer in the catalogue or integrations", id)
		}
	}
	// And the catalogue + integrations are exactly what was seeded plus
	// what was added since.
	now := IDs()
	slices.Sort(now)
	all := append(slices.Clone(knownAtMigration), addedAfterMigration...)
	all = append(all, excludedFromSeed...)
	slices.Sort(all)
	if !slices.Equal(now, all) {
		t.Fatalf("catalogue + integrations %v\nwant seeded + addedAfterMigration %v\n"+
			"(a new adapter starts off for every customer: add its id to addedAfterMigration)", now, all)
	}
}

// addedAfterMigration lists adapters added after migration 0085. They were
// not seeded, so they start off for every customer until Involve enables
// them.
var addedAfterMigration = []string{}

// knownAtMigration is the catalogue + integrations as they stood when
// migration 0085 was written. Adapters added after it are not in this list
// (they start off), so don't add to it.
var knownAtMigration = []string{
	"aten_pdu", "mtr_windows", "netgear_m4250", "aurora_rxt", "aurora_vpx",
	"aurora_dido", "crestron", "poly_videoos", "poly_tc", "cisco_roomos",
	"cisco_tc", "philips_sicp", "nec_projector", "sony_bravia", "tesira",
	"visca_over_ip", "rest", "websocket", "telnet", "serial", "ping",
	"poly_lens", "neat_pulse",
}

// excludedFromSeed existed at migration time but isn't seeded for everyone:
// the test-only fake adapter goes only to customers that already had fake
// devices (a separate statement in 0085).
var excludedFromSeed = []string{FakeID}
