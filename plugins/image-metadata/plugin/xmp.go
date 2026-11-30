package plugin

import (
	"bytes"
	"encoding/xml"
	"strings"
)

// Bounds of the XMP walk.
const (
	maxXMPTokens     = 100_000
	maxXMPDepth      = 64
	maxXMPValueBytes = 16 << 10
)

const (
	nsRDF       = "http://www.w3.org/1999/02/22-rdf-syntax-ns#"
	nsXML       = "http://www.w3.org/XML/1998/namespace"
	nsDC        = "http://purl.org/dc/elements/1.1/"
	nsPhotoshop = "http://ns.adobe.com/photoshop/1.0/"
	nsXMP       = "http://ns.adobe.com/xap/1.0/"
	nsIPTCCore  = "http://iptc.org/std/Iptc4xmpCore/1.0/xmlns/"
	nsIPTCExt   = "http://iptc.org/std/Iptc4xmpExt/2008-02-29/"
)

// xmpProperties are the XMP properties this plugin reads, by expanded name.
var xmpProperties = map[xml.Name]bool{
	{Space: nsDC, Local: "title"}:              true,
	{Space: nsDC, Local: "description"}:        true,
	{Space: nsDC, Local: "subject"}:            true,
	{Space: nsDC, Local: "creator"}:            true,
	{Space: nsDC, Local: "rights"}:             true,
	{Space: nsPhotoshop, Local: "Headline"}:    true,
	{Space: nsPhotoshop, Local: "Credit"}:      true,
	{Space: nsPhotoshop, Local: "Source"}:      true,
	{Space: nsPhotoshop, Local: "DateCreated"}: true,
	{Space: nsPhotoshop, Local: "City"}:        true,
	{Space: nsPhotoshop, Local: "State"}:       true,
	{Space: nsPhotoshop, Local: "Country"}:     true,
	{Space: nsXMP, Local: "CreateDate"}:        true,
	{Space: nsIPTCCore, Local: "Location"}:     true,
	{Space: nsIPTCExt, Local: "PersonInImage"}: true,
}

// xmpData maps each property read to its values: every item of an rdf:Bag
// or rdf:Seq, every language alternative of an rdf:Alt (x-default, else the
// first, leading; repeated texts kept once), or the simple value of an
// element or of an rdf:Description attribute.
type xmpData map[xml.Name][]string

func (x xmpData) first(space, local string) string {
	if v := x[xml.Name{Space: space, Local: local}]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func (x xmpData) all(space, local string) []string {
	return x[xml.Name{Space: space, Local: local}]
}

type xmpItem struct{ lang, text string }

// property is the XMP property element being read.
type property struct {
	name      xml.Name
	depth     int
	container string // Alt, Bag or Seq
	direct    strings.Builder
	items     []xmpItem
	inItem    bool
	itemDepth int
	itemLang  string
	itemText  strings.Builder
}

// parseXMP reads an XMP packet with encoding/xml, which never resolves
// external entities. Malformed XML yields the properties read before it.
func parseXMP(packet []byte) xmpData {
	out := xmpData{}
	d := xml.NewDecoder(bytes.NewReader(packet))
	d.Strict = false
	depth := 0
	var cur *property
	for n := 0; n < maxXMPTokens; n++ {
		tok, err := d.Token()
		if err != nil {
			return out
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if depth > maxXMPDepth {
				return out
			}
			switch {
			case cur == nil && t.Name == xml.Name{Space: nsRDF, Local: "Description"}:
				for _, a := range t.Attr {
					if xmpProperties[a.Name] {
						out.add(a.Name, []string{a.Value})
					}
				}
			case cur == nil && xmpProperties[t.Name]:
				cur = &property{name: t.Name, depth: depth}
			case cur != nil && depth == cur.depth+1 && t.Name.Space == nsRDF:
				cur.container = t.Name.Local
			case cur != nil && !cur.inItem && depth == cur.depth+2 && t.Name == xml.Name{Space: nsRDF, Local: "li"}:
				cur.inItem, cur.itemDepth, cur.itemLang = true, depth, ""
				cur.itemText.Reset()
				for _, a := range t.Attr {
					if a.Name == (xml.Name{Space: nsXML, Local: "lang"}) {
						cur.itemLang = a.Value
					}
				}
			}
		case xml.CharData:
			switch {
			case cur == nil:
			case cur.inItem && depth == cur.itemDepth:
				appendBounded(&cur.itemText, t)
			case depth == cur.depth:
				appendBounded(&cur.direct, t)
			}
		case xml.EndElement:
			if cur != nil && cur.inItem && depth == cur.itemDepth {
				if len(cur.items) < maxListValues {
					cur.items = append(cur.items, xmpItem{lang: cur.itemLang, text: cur.itemText.String()})
				}
				cur.inItem = false
			}
			if cur != nil && depth == cur.depth {
				out.add(cur.name, cur.values())
				cur = nil
			}
			depth--
		}
	}
	return out
}

// add records the first non-blank values of a property: a blank attribute or
// empty item never hides a later real value of the same property.
func (x xmpData) add(name xml.Name, values []string) {
	if _, seen := x[name]; seen {
		return
	}
	kept := make([]string, 0, len(values))
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			kept = append(kept, v)
		}
	}
	if len(kept) > 0 {
		x[name] = kept
	}
}

func (p *property) values() []string {
	if len(p.items) == 0 {
		if v := strings.TrimSpace(p.direct.String()); v != "" {
			return []string{v}
		}
		return nil
	}
	if p.container == "Alt" {
		lead := 0
		for n, it := range p.items {
			if strings.EqualFold(it.lang, "x-default") {
				lead = n
				break
			}
		}
		// x-default usually repeats one of the languages: keep each text once.
		out := []string{p.items[lead].text}
		seen := map[string]bool{altKey(p.items[lead].text): true}
		for n, it := range p.items {
			if key := altKey(it.text); n != lead && key != "" && !seen[key] {
				seen[key] = true
				out = append(out, it.text)
			}
		}
		return out
	}
	out := make([]string, 0, len(p.items))
	for _, it := range p.items {
		out = append(out, it.text)
	}
	return out
}

func altKey(text string) string {
	return strings.ToLower(strings.Join(strings.Fields(text), " "))
}

func appendBounded(b *strings.Builder, data []byte) {
	if room := maxXMPValueBytes - b.Len(); room > 0 {
		b.Write(data[:min(len(data), room)])
	}
}
