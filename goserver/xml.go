package main

import (
	"strconv"
	"strings"
)

// Replies are a single XML element whose name is the result (LoginSuccess, RegisterError, ...)
// with data in attributes; error reasons go in the element text. The client parses them with
// rapidxml, so attribute order is irrelevant to it, but we keep a stable order for diffing.

// attr is one name/value pair; value is formatted with fmt-like rules for ints and strings.
type attr struct {
	name  string
	value string
}

func a(name string, value any) attr {
	switch v := value.(type) {
	case string:
		return attr{name, v}
	case int:
		return attr{name, strconv.Itoa(v)}
	case int64:
		return attr{name, strconv.FormatInt(v, 10)}
	default:
		panic("unsupported attribute type")
	}
}

var textEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func escapeText(s string) string { return textEscaper.Replace(s) }

// quoteAttr matches Python's xml.sax.saxutils.quoteattr, including its choice of quote character.
func quoteAttr(s string) string {
	s = escapeText(s)
	s = strings.NewReplacer("\n", "&#10;", "\r", "&#13;", "\t", "&#9;").Replace(s)
	if strings.Contains(s, `"`) {
		if strings.Contains(s, "'") {
			return `"` + strings.ReplaceAll(s, `"`, "&quot;") + `"`
		}
		return "'" + s + "'"
	}
	return `"` + s + `"`
}

func attrs(list []attr) string {
	var b strings.Builder
	for _, at := range list {
		b.WriteByte(' ')
		b.WriteString(at.name)
		b.WriteByte('=')
		b.WriteString(quoteAttr(at.value))
	}
	return b.String()
}

// element renders <name attrs.../>.
func element(name string, list ...attr) string {
	return "<" + name + attrs(list) + "/>"
}

// elementText renders <name attrs...>text</name>.
func elementText(name, text string, list ...attr) string {
	return "<" + name + attrs(list) + ">" + escapeText(text) + "</" + name + ">"
}

// openTag renders <name attrs...> for elements with children.
func openTag(name string, list ...attr) string {
	return "<" + name + attrs(list) + ">"
}

func boolText(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
