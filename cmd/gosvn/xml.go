package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
)

//nolint:gochecknoglobals // immutable escaping tables, as in libsvn_subr/xml.c
var (
	xmlText      = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\r", "&#13;")
	xmlAttribute = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&apos;", "\r", "&#13;", "\n", "&#10;", "\t", "&#9;")
)

// writeXML writes a document in the layout of svn.
func writeXML(output io.Writer, value any) error {
	if _, err := io.WriteString(output, xml.Header); err != nil {
		return fmt.Errorf("write xml header: %w", err)
	}
	return writeXMLElements(output, value)
}

// writeXMLElements writes an element, or a slice of them, one tag per line and
// one attribute per line. Only elements with text stay on one line.
func writeXMLElements(output io.Writer, value any) error {
	data, err := xml.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode xml: %w", err)
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var layout xmlLayout
	for {
		token, tokenErr := decoder.Token()
		if errors.Is(tokenErr, io.EOF) {
			break
		}
		if tokenErr != nil {
			return fmt.Errorf("format xml: %w", tokenErr)
		}
		layout.write(token)
	}
	if _, err = layout.out.WriteTo(output); err != nil {
		return fmt.Errorf("write xml: %w", err)
	}
	return nil
}

type xmlLayout struct {
	out  bytes.Buffer
	open bool // whether the last token is a start tag
}

func (l *xmlLayout) write(token xml.Token) {
	switch token := token.(type) {
	case xml.StartElement:
		if l.open {
			l.out.WriteByte('\n')
		}
		l.out.WriteString("<" + token.Name.Local)
		for _, attribute := range token.Attr {
			fmt.Fprintf(&l.out, "\n   %s=\"%s\"", attribute.Name.Local, xmlAttribute.Replace(attribute.Value))
		}
		l.out.WriteByte('>')
		l.open = true
	case xml.CharData:
		l.out.WriteString(xmlText.Replace(string(token)))
		l.open = false
	case xml.EndElement:
		l.close(token.Name.Local)
		l.open = false
	}
}

func (l *xmlLayout) close(name string) {
	switch {
	case !l.open:
	case name == "against":
		l.out.Truncate(l.out.Len() - 1)
		l.out.WriteString("/>\n")
		return
	case !xmlHoldsText(name):
		l.out.WriteByte('\n')
	}
	l.out.WriteString("</" + name + ">\n")
}

// xmlHoldsText reports whether an empty element is empty text, not an empty list.
func xmlHoldsText(name string) bool {
	switch name {
	case "msg", "author", "owner", "comment", "property", "inherited_property":
		return true
	}
	return false
}
