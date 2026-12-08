package gosdk

import (
	"testing"
)

const heroesBody = `<?xml version="1.0" encoding="UTF-8"?>
<heroes response_code="OK">
    <hero id="1" name="Anti-Mage" key="npc_dota_hero_antimage" icon_path="https://cdn.example.com/heroes/antimage.png"/>
    <hero id="3" name="Unknown Hero" key="npc_dota_hero_unknown"/>
</heroes>`

func TestClient_Heroes(t *testing.T) {
	c := newCatalogClient(t)

	heroes, err := c.Heroes(t.Context())
	if err != nil {
		t.Fatalf("Heroes: %v", err)
	}
	if len(heroes) != 2 {
		t.Fatalf("got %d heroes, want 2", len(heroes))
	}
	if heroes[0].ID != 1 || heroes[0].Name != "Anti-Mage" || heroes[0].Key != "npc_dota_hero_antimage" {
		t.Errorf("hero 0 = %+v", heroes[0])
	}
	if v, ok := heroes[0].IconPath.Get(); !ok || v != "https://cdn.example.com/heroes/antimage.png" {
		t.Errorf("hero 0 icon = %q, %v", v, ok)
	}
	if _, ok := heroes[1].IconPath.Get(); ok {
		t.Error("hero without icon_path has an icon")
	}
}

func TestClient_Hero_ByKey(t *testing.T) {
	c := newCatalogClient(t)

	h, err := c.Hero(t.Context(), "npc_dota_hero_antimage")
	if err != nil || h == nil {
		t.Fatalf("Hero = %v, %v", h, err)
	}
	if h.ID != 1 || h.Name != "Anti-Mage" {
		t.Errorf("hero = %+v", *h)
	}
}

func TestClient_Hero_UnknownKeyIsNilNotError(t *testing.T) {
	c := newCatalogClient(t)

	h, err := c.Hero(t.Context(), "no_such_hero")
	if err != nil {
		t.Fatalf("unknown key returned an error: %v", err)
	}
	if h != nil {
		t.Fatalf("unknown key returned %+v", *h)
	}
}
