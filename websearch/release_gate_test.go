//go:build solreleasegate

package websearch

import (
	"testing"

	"github.com/airlockrun/sol/provider"
)

func TestKimiActiveSearchTierReleaseGate(t *testing.T) {
	catalog, err := provider.AllProviders()
	if err != nil {
		t.Fatal(err)
	}
	moonshot := catalog["moonshotai"]
	if moonshot == nil || len(moonshot.Models) == 0 {
		t.Fatal("release requires an active Moonshot model catalog")
	}
	selected := pickSearchModel("moonshotai", []string{"k2"})
	if selected == "" {
		t.Fatal("release requires an eligible active Kimi K2 search-tier model; the kimi-k2.6 fallback does not establish availability or native-search compatibility")
	}
	if got := DefaultModel("kimi"); got != selected {
		t.Fatalf("Kimi default = %q, want active tier selection %q", got, selected)
	}
}
