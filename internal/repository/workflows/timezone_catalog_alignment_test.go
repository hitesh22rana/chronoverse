//nolint:testpackage // Pins the schedule timezone catalogs beside the schedule helpers.
package workflows

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hitesh22rana/wallcron"
)

// TestTimezoneManifestAndDashboardCatalogAlignment pins the wallcron
// catalog the server resolves schedules through, the shared timezone
// manifest, and the dashboard catalog to one another and to the
// deployment image tzdata floor, offline. The manifest
// (scripts/timezone/timezone-manifest.json) is generated from the
// Alpine tzdata build profile -- IANA release files including
// backward, excluding backzone -- so merged names such as Africa/Accra
// are aliases of Africa/Abidjan exactly as the image links them; a
// catalog generated from a host tzdata.zi built with backzone would
// split them into separate canonical zones and fail here. The wallcron
// catalog version and canonical names must equal the manifest, and
// every manifest canonical name must resolve to itself and every alias
// to the claimed name, in the manifest spelling and in lowercase and
// uppercase, so a wallcron upgrade or a manifest regeneration cannot
// drift from the other side and case-insensitive resolution covers
// every manifest name. The dashboard catalog must equal the manifest
// exactly (version, canonical names, alias pairs), so regenerating one
// side without the other fails here instead of making a stored zone
// uneditable or splitting a schedule key.
type timezoneManifest struct {
	Version   string      `json:"version"`
	Canonical []string    `json:"canonical"`
	Aliases   [][2]string `json:"aliases"`
}

func loadTimezoneManifest(t *testing.T) timezoneManifest {
	t.Helper()
	contents, readErr := os.ReadFile(
		"../../../scripts/timezone/timezone-manifest.json",
	)
	if readErr != nil {
		t.Fatalf("read timezone manifest: %v", readErr)
	}
	var manifest timezoneManifest
	if parseErr := json.Unmarshal(contents, &manifest); parseErr != nil {
		t.Fatalf("parse timezone manifest: %v", parseErr)
	}
	return manifest
}

func checkTimezoneManifestFloorAndCounts(t *testing.T, manifest timezoneManifest) {
	t.Helper()
	dockerfile, readErr := os.ReadFile("../../../Dockerfile")
	if readErr != nil {
		t.Fatalf("read Dockerfile: %v", readErr)
	}
	floor := regexp.MustCompile(`"tzdata>=(\d{4}[a-z])-r\d+"`).
		FindStringSubmatch(string(dockerfile))
	if len(floor) < 2 || manifest.Version != floor[1] {
		t.Fatalf(
			"manifest version %q does not match Dockerfile tzdata floor %v",
			manifest.Version, floor,
		)
	}
	// Exact counts: a regeneration that drops zones or changes the
	// build profile must update these deliberately, not slip through.
	if len(manifest.Canonical) != 343 {
		t.Fatalf(
			"manifest has %d canonical zones, want 343 (tzdata %s, Alpine profile)",
			len(manifest.Canonical), manifest.Version,
		)
	}
	if len(manifest.Aliases) != 254 {
		t.Fatalf(
			"manifest has %d aliases, want 254 (tzdata %s, Alpine profile)",
			len(manifest.Aliases), manifest.Version,
		)
	}
}

func checkTimezoneManifestNames(t *testing.T, manifest timezoneManifest) {
	t.Helper()
	// No duplicates and no lowercase collisions: the dashboard folds
	// names through a lowercase map, so case-variants must agree.
	storedByLowerCase := make(map[string]string)
	seenNames := make(map[string]bool)
	record := func(name, stored string) {
		if seenNames[name] {
			t.Errorf("duplicate manifest name %q", name)
		}
		seenNames[name] = true
		if previous, ok := storedByLowerCase[strings.ToLower(name)]; ok && previous != stored {
			t.Errorf("lowercase collision: %q denotes both %q and %q", name, previous, stored)
		}
		storedByLowerCase[strings.ToLower(name)] = stored
	}
	check := func(name, stored string) {
		for _, spelling := range []string{name, strings.ToLower(name), strings.ToUpper(name)} {
			got, resolveErr := wallcron.CanonicalTimezone(spelling)
			if resolveErr != nil {
				t.Errorf("CanonicalTimezone manifest timezone %q: %v", spelling, resolveErr)
				continue
			}
			if got != stored {
				t.Errorf("manifest timezone %q stored as %q, want %q", spelling, got, stored)
			}
		}
	}
	for _, zone := range manifest.Canonical {
		record(zone, zone)
		check(zone, zone)
	}
	for _, pair := range manifest.Aliases {
		record(pair[0], pair[1])
		check(pair[0], pair[1])
	}
}

func catalogSection(t *testing.T, text, marker string) string {
	t.Helper()
	index := strings.Index(text, marker)
	if index < 0 {
		t.Fatalf("dashboard timezone catalog missing %q; regenerate the catalog", marker)
	}
	return text[index:]
}

func checkDashboardTimezoneCatalog(t *testing.T, manifest timezoneManifest) {
	t.Helper()
	contents, readErr := os.ReadFile(
		"../../../dashboard/src/features/workflows/timezone-catalog.ts",
	)
	if readErr != nil {
		t.Fatalf("read dashboard timezone catalog: %v", readErr)
	}
	text := string(contents)
	version := regexp.MustCompile(`timezoneCatalogVersion = "([^"]+)"`).
		FindStringSubmatch(text)
	if len(version) < 2 || version[1] != manifest.Version {
		t.Fatalf(
			"dashboard catalog version %v does not match manifest version %q; "+
				"regenerate the catalog from scripts/timezone/timezone-manifest.json",
			version, manifest.Version,
		)
	}
	canonicalSection := catalogSection(t, text, "export const canonicalTimezones")
	end := strings.Index(canonicalSection, "\n]")
	if end < 0 {
		t.Fatalf("dashboard catalog canonical section unterminated; regenerate the catalog")
	}
	canonicalSection = canonicalSection[:end]
	aliasSection := catalogSection(t, text, "export const timezoneAliasEntries")

	catalogCanonical := make([]string, 0, len(manifest.Canonical))
	for _, match := range regexp.MustCompile(`"([^"]+)"`).
		FindAllStringSubmatch(canonicalSection, -1) {
		catalogCanonical = append(catalogCanonical, match[1])
	}
	if !slices.Equal(catalogCanonical, manifest.Canonical) {
		t.Errorf(
			"dashboard catalog has %d canonical zones, manifest has %d; "+
				"regenerate the catalog from scripts/timezone/timezone-manifest.json",
			len(catalogCanonical), len(manifest.Canonical),
		)
	}
	catalogAliases := make([][2]string, 0, len(manifest.Aliases))
	for _, match := range regexp.MustCompile(`\["([^"]+)", "([^"]+)"\]`).
		FindAllStringSubmatch(aliasSection, -1) {
		catalogAliases = append(catalogAliases, [2]string{match[1], match[2]})
	}
	if !slices.Equal(catalogAliases, manifest.Aliases) {
		t.Errorf(
			"dashboard catalog has %d aliases, manifest has %d; "+
				"regenerate the catalog from scripts/timezone/timezone-manifest.json",
			len(catalogAliases), len(manifest.Aliases),
		)
	}
}

func checkWallcronTimezoneCatalog(t *testing.T, manifest timezoneManifest) {
	t.Helper()
	if got := wallcron.TimezoneCatalogVersion(); got != manifest.Version {
		t.Fatalf(
			"wallcron catalog version %q does not match manifest version %q; "+
				"upgrade wallcron and regenerate the manifest together",
			got, manifest.Version,
		)
	}
	if got := wallcron.Timezones(); !slices.Equal(got, manifest.Canonical) {
		t.Fatalf(
			"wallcron catalog has %d canonical zones, manifest has %d; "+
				"upgrade wallcron and regenerate the manifest together",
			len(got), len(manifest.Canonical),
		)
	}
}

func TestTimezoneManifestAndDashboardCatalogAlignment(t *testing.T) {
	t.Parallel()
	manifest := loadTimezoneManifest(t)
	checkTimezoneManifestFloorAndCounts(t, manifest)
	checkWallcronTimezoneCatalog(t, manifest)
	checkTimezoneManifestNames(t, manifest)
	checkDashboardTimezoneCatalog(t, manifest)
}
