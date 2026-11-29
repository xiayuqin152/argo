package appupdate

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
)

// parsePlist reads the top-level <dict> of an XML property list into its
// scalar string values. Nested dictionaries and arrays are skipped, so an
// Info.plist such as Argo's (which contains NSAppTransportSecurity) is fully
// supported without a plist dependency.
func parsePlist(data []byte) (map[string]string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("没有找到 plist 的 dict")
		}
		if err != nil {
			return nil, err
		}
		if start, ok := tok.(xml.StartElement); ok && start.Name.Local == "dict" {
			return parseTopDict(dec)
		}
	}
}

func parseTopDict(dec *xml.Decoder) (map[string]string, error) {
	values := map[string]string{}
	key := ""
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return nil, errors.New("plist 的 dict 没有结束")
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "key" {
				text, err := elementText(dec, "key")
				if err != nil {
					return nil, err
				}
				key = strings.TrimSpace(text)
				continue
			}
			switch t.Name.Local {
			case "dict", "array":
				if err := skipElement(dec, t.Name.Local); err != nil {
					return nil, err
				}
			default:
				text, err := elementText(dec, t.Name.Local)
				if err != nil {
					return nil, err
				}
				if key != "" {
					values[key] = text
					key = ""
				}
			}
		case xml.EndElement:
			if t.Name.Local == "dict" {
				return values, nil
			}
		}
	}
}

// elementText consumes the current element (whose start was already read)
// and returns its character data, which for plist scalars is the whole value.
func elementText(dec *xml.Decoder, name string) (string, error) {
	var b strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.CharData:
			b.Write(t)
		case xml.StartElement:
			if err := skipElement(dec, t.Name.Local); err != nil {
				return "", err
			}
		case xml.EndElement:
			if t.Name.Local == name {
				return b.String(), nil
			}
		}
	}
}

// skipElement consumes through the matching end tag of name.
func skipElement(dec *xml.Decoder, name string) error {
	depth := 1
	for depth > 0 {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
		case xml.EndElement:
			depth--
			if depth == 0 && t.Name.Local != name {
				return errors.New("plist 元素没有正确结束")
			}
		}
	}
	return nil
}
