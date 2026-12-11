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
	selected := pickKimiSearchModel(moonshot)
	if selected == "" {
		t.Fatal("release requires an eligible active Kimi K3.1 official-tool search model")
	}
	if got := DefaultModel("kimi"); got != selected {
		t.Fatalf("Kimi default = %q, want active tier selection %q", got, selected)
	}
}
