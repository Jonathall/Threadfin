package src

import (
	"encoding/xml"
	"time"
)

// XMLTV : XMLTV Datei
type XMLTV struct {
	Generator string   `xml:"generator-info-name,attr"`
	Source    string   `xml:"source-info-name,attr"`
	XMLName   xml.Name `xml:"tv"`

	Channel []*Channel `xml:"channel"`
	Program []*Program `xml:"programme"`

	// programsByChannel indexes Program by channel ID, built once when a
	// provider file is parsed and cached (see buildProgramIndex). The
	// cache fields record the source file identity so a changed file is
	// re-parsed instead of serving a stale parse under the same path.
	programsByChannel map[string][]*Program
	cacheModTime      time.Time
	cacheSize         int64
}

// Channel : Kanäle
type Channel struct {
	XMLName     xml.Name      `xml:"channel"`
	ID          string        `xml:"id,attr"`
	DisplayName []DisplayName `xml:"display-name"`
	Icon        Icon          `xml:"icon"`
	Live        bool          `xml:"live,omitempty"`
	Active      bool          `xml:"active,omitempty"`
}

// DisplayName : Kanalname
type DisplayName struct {
	Value string `xml:",chardata"`
}

// Icon : Senderlogo
type Icon struct {
	Src string `xml:"src,attr"`
}

// Program : Programme
type Program struct {
	XMLName xml.Name `xml:"programme"`
	Channel string   `xml:"channel,attr"`
	Start   string   `xml:"start,attr"`
	Stop    string   `xml:"stop,attr"`

	Title           []*Title         `xml:"title"`
	SubTitle        []*SubTitle      `xml:"sub-title"`
	Desc            []*Desc          `xml:"desc"`
	Category        []*Category      `xml:"category"`
	Country         []*Country       `xml:"country"`
	EpisodeNum      []*EpisodeNum    `xml:"episode-num"`
	Poster          []Poster         `xml:"icon"`
	Credits         Credits          `xml:"credits,omitempty"` //`xml:",innerxml,omitempty"`
	Rating          []Rating         `xml:"rating"`
	StarRating      []StarRating     `xml:"star-rating"`
	Language        []*Language      `xml:"language"`
	Video           Video            `xml:"video"`
	Date            string           `xml:"date"`
	Length          *Length          `xml:"length,omitempty"`
	Audio           *Audio           `xml:"audio,omitempty"`
	Subtitles       []*Subtitles     `xml:"subtitles,omitempty"`
	PreviouslyShown *PreviouslyShown `xml:"previously-shown"`
	New             *New             `xml:"new"`
	Live            *Live            `xml:"live"`
	Premiere        *Live            `xml:"premiere"`
}

// Title : Programmtitel
type Title struct {
	Lang  string `xml:"lang,attr"`
	Value string `xml:",chardata"`
}

// SubTitle : Kurzbeschreibung
type SubTitle struct {
	Lang  string `xml:"lang,attr"`
	Value string `xml:",chardata"`
}

// Desc : Programmbeschreibung
type Desc struct {
	Lang  string `xml:"lang,attr"`
	Value string `xml:",chardata"`
}

// Category : Kategorien
type Category struct {
	Lang  string `xml:"lang,attr"`
	Value string `xml:",chardata"`
}

// Rating : Bewertung
type Rating struct {
	System string `xml:"system,attr"`
	Value  string `xml:"value"`
	Icon   []Icon `xml:"icon"`
}

// StarRating : Bewertung / Kritiken
type StarRating struct {
	Value  string `xml:"value"`
	System string `xml:"system,attr"`
}

// Language : Sprachen
type Language struct {
	Value string `xml:",chardata"`
}

// Country : Länder
type Country struct {
	Lang  string `xml:"lang,attr"`
	Value string `xml:",chardata"`
}

// EpisodeNum : Episodennummerierung
type EpisodeNum struct {
	System string `xml:"system,attr"`
	Value  string `xml:",chardata"`
}

// Poster : Programmposter / Cover
type Poster struct {
	Height string `xml:"height,attr"`
	Src    string `xml:"src,attr"`
	Value  string `xml:",chardata"`
	Width  string `xml:"width,attr"`
}

// Credits : Credits
type Credits struct {
	Director  []Director  `xml:"director,omitempty"`
	Actor     []Actor     `xml:"actor,omitempty"`
	Writer    []Writer    `xml:"writer,omitempty"`
	Presenter []Presenter `xml:"presenter,omitempty"`
	Producer  []Producer  `xml:"producer,omitempty"`
}

// Director : Director
type Director struct {
	Value string `xml:",chardata"`
}

// Actor : Actor
type Actor struct {
	Value string `xml:",chardata"`
	Role  string `xml:"role,attr,omitempty"`
}

// Writer : Writer
type Writer struct {
	Value string `xml:",chardata"`
}

// Presenter : Presenter
type Presenter struct {
	Value string `xml:",chardata"`
}

// Producer : Producer
type Producer struct {
	Value string `xml:",chardata"`
}

// Video : Video Metadaten
type Video struct {
	Aspect  string `xml:"aspect,omitempty"`
	Colour  string `xml:"colour,omitempty"`
	Present string `xml:"present,omitempty"`
	Quality string `xml:"quality,omitempty"`
}

// PreviouslyShown : Widerholung bzw. Erstausstrahlung
type PreviouslyShown struct {
	Start string `xml:"start,attr"`
}

// New : Sendung als neu deklarieren
type New struct {
	Value string `xml:",chardata"`
}

// Live : Sendung als Liveübertragung deklarieren
type Live struct {
	Value string `xml:",chardata"`
}

// Length : Programmlänge
type Length struct {
	Units string `xml:"units,attr,omitempty"`
	Value string `xml:",chardata"`
}

// Audio : Audioparameter
type Audio struct {
	Present string `xml:"present,omitempty"`
	Stereo  string `xml:"stereo,omitempty"`
}

// Subtitles : Untertitel
type Subtitles struct {
	Type     string `xml:"type,attr,omitempty"`
	Language string `xml:"language,omitempty"`
}
