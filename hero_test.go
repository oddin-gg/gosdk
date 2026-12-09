package gosdk

import (
	"context"
	"errors"
	"testing"
)

const heroesBody = `<?xml version="1.0" encoding="UTF-8"?>
<heroes response_code="OK">
    <hero id="1" name="Anti-Mage" key="antimage" icon_path="https://cdn.example.com/heroes/antimage.png"/>
    <hero id="3" name="Unknown Hero" key="unknown"/>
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
	if heroes[0].ID != 1 || heroes[0].Name != "Anti-Mage" || heroes[0].Key != "antimage" {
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

	h, err := c.Hero(t.Context(), "antimage")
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

func TestClient_HeroLookupsKeepTheErrorChain(t *testing.T) {
	c := newCatalogClient(t)
	ended, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := c.Heroes(ended); !errors.Is(err, context.Canceled) {
		t.Errorf("Heroes error = %v, want it to wrap context.Canceled", err)
	}
	if h, err := c.Hero(ended, "pudge"); h != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("Hero = %v, %v, want nil and an error wrapping context.Canceled", h, err)
	}
}
