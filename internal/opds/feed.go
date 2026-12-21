package opds

import (
	"bytes"
	"encoding/xml"
	"net/http"
)

const (
	AtomNS = "http://www.w3.org/2005/Atom"
	OPDSNS = "http://opds-spec.org/2010/catalog"
	PSENS  = "http://vaemendis.net/opds-pse/ns"

	MimeNavigation  = "application/atom+xml;profile=opds-catalog;kind=navigation"
	MimeAcquisition = "application/atom+xml;profile=opds-catalog;kind=acquisition"

	RelSelf        = "self"
	RelStart       = "start"
	RelNext        = "next"
	RelPrevious    = "previous"
	RelSubsection  = "subsection"
	RelAcquisition = "http://opds-spec.org/acquisition"
	RelImage       = "http://opds-spec.org/image"
	RelThumbnail   = "http://opds-spec.org/image/thumbnail"
	RelPSEStream   = "http://vaemendis.net/opds-pse/stream"
)

// Feed represents an OPDS 1.2 Atom XML feed with OPDS-PSE namespace support.
type Feed struct {
	XMLName   xml.Name `xml:"feed"`
	Xmlns     string   `xml:"xmlns,attr"`
	XmlnsOPDS string   `xml:"xmlns:opds,attr"`
	XmlnsPSE  string   `xml:"xmlns:pse,attr"`
	ID        string   `xml:"id"`
	Title     string   `xml:"title"`
	Updated   string   `xml:"updated"`
	Author    *Author  `xml:"author,omitempty"`
	Links     []Link   `xml:"link"`
	Entries   []Entry  `xml:"entry"`
}

// Author identifies the feed publisher.
type Author struct {
	Name string `xml:"name"`
}

// Link represents an Atom/OPDS/OPDS-PSE link element.
type Link struct {
	Rel      string `xml:"rel,attr"`
	Href     string `xml:"href,attr"`
	Type     string `xml:"type,attr,omitempty"`
	Title    string `xml:"title,attr,omitempty"`
	Length   int64  `xml:"length,attr,omitempty"`
	PSECount int    `xml:"pse:count,attr,omitempty"`
}

// Entry represents either a folder (navigation) or a comic (acquisition + PSE stream).
type Entry struct {
	ID      string   `xml:"id"`
	Title   string   `xml:"title"`
	Updated string   `xml:"updated"`
	Content *Content `xml:"content,omitempty"`
	Links   []Link   `xml:"link"`
}

// Content holds optional entry text description.
type Content struct {
	Type string `xml:"type,attr"`
	Body string `xml:",chardata"`
}

func newFeed(id, title, updated string) Feed {
	return Feed{
		Xmlns:     AtomNS,
		XmlnsOPDS: OPDSNS,
		XmlnsPSE:  PSENS,
		ID:        id,
		Title:     title,
		Updated:   updated,
		Author:    &Author{Name: "comic-opds"},
	}
}

func writeFeed(w http.ResponseWriter, contentType string, feed Feed) {
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	enc := xml.NewEncoder(&buf)
	enc.Indent("", "  ")
	if err := enc.Encode(feed); err != nil {
		http.Error(w, "failed to encode OPDS feed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", contentType+";charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
