package xml

import (
	"encoding/xml"
	"testing"
)

func TestHeroesResponse_Decode(t *testing.T) {
	const body = `<?xml version="1.0" encoding="UTF-8"?>
<heroes response_code="OK">
    <hero id="1" name="Anti-Mage" key="npc_dota_hero_antimage" icon_path="https://cdn.example.com/heroes/antimage.png"/>
    <hero id="2" name="Axe" key="npc_dota_hero_axe" icon_path="https://cdn.example.com/heroes/axe.png"/>
    <hero id="3" name="Unknown Hero" key="npc_dota_hero_unknown"/>
</heroes>`
	var r HeroesResponse
	if err := xml.Unmarshal([]byte(body), &r); err != nil {
		t.Fatal(err)
	}
	if r.Code() != "OK" {
		t.Errorf("code = %q", r.Code())
	}
	if len(r.Heroes) != 3 {
		t.Fatalf("got %d heroes", len(r.Heroes))
	}
	h := r.Heroes[0]
	if h.ID != 1 || h.Name != "Anti-Mage" || h.Key != "npc_dota_hero_antimage" {
		t.Errorf("hero 0 = %+v", h)
	}
	if h.IconPath == nil || *h.IconPath != "https://cdn.example.com/heroes/antimage.png" {
		t.Errorf("hero 0 icon = %v", h.IconPath)
	}
	if r.Heroes[2].IconPath != nil {
		t.Errorf("hero without icon_path has %q", *r.Heroes[2].IconPath)
	}
}

func TestHeroesResponse_IDIsAFullUnsignedInt(t *testing.T) {
	var r HeroesResponse
	if err := xml.Unmarshal([]byte(`<heroes><hero id="4294967295" name="n" key="k"/></heroes>`), &r); err != nil {
		t.Fatal(err)
	}
	if r.Heroes[0].ID != 4294967295 {
		t.Fatalf("id = %d", r.Heroes[0].ID)
	}
}
