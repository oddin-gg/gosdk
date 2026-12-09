package xml

import (
	"encoding/xml"

	"github.com/oddin-gg/gosdk/types"
)

// HeroesResponse is the body of GET /descriptions/heroes: the one global
// list of Dota 2 heroes (no locale).
type HeroesResponse struct {
	XMLName      xml.Name `xml:"heroes"`
	ResponseCode string   `xml:"response_code,attr"`
	Heroes       []Hero   `xml:"hero,omitempty"`
}

// Code ...
func (h HeroesResponse) Code() types.ResponseCode {
	return types.ResponseCode(h.ResponseCode)
}

// Hero is one <hero> entry. IconPath is the full CDN URL of the icon and
// is absent for a hero without one.
type Hero struct {
	ID       uint32  `xml:"id,attr"`
	Name     string  `xml:"name,attr"`
	Key      string  `xml:"key,attr"`
	IconPath *string `xml:"icon_path,attr,omitempty"`
}
