package inquiries

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
)

// The form of an answer (SM-INQ-016): Markdown without images and HTML, whose links go to hosts the space lists. The model
// is told what is wrong and may try again: the form says nothing about the space, unlike what the scan finds.
//
// The text is looked at twice, because whoever shows it may read Markdown in another way: as this parser reads it, and as
// plain text outside the code it finds.

var markdown = goldmark.New(goldmark.WithExtensions(extension.GFM)).Parser()

var (
	reTag     = regexp.MustCompile(`<[A-Za-z/!?]`)
	reAddress = regexp.MustCompile(`(?i)(?:\b[a-z][a-z0-9+.-]*:(?://|\\\\)|\bwww\.)[^\s<>]*`)
	// reLink is a link's address: nothing but a plain host may stand before the first "/", "?" or "#".
	reLink = regexp.MustCompile(`^(?i:https)://([A-Za-z0-9.-]+)(?:[/?#][^\s\\]*)?$`)
)

func badAnswer(format string, a ...any) error {
	var v apperr.Validation
	v.Add("answer", format, a...)
	return v.Err()
}

// checkForm refuses an answer whose form is not allowed. hosts are the space's link hosts.
func checkForm(answer string, hosts []string) error {
	if strings.ContainsFunc(answer, func(c rune) bool { return unicode.IsControl(c) && c != '\n' && c != '\t' && c != '\r' }) {
		return badAnswer("must not have control characters")
	}
	link := func(to string) error {
		if m := reLink.FindStringSubmatch(to); m != nil {
			for _, h := range hosts {
				if strings.EqualFold(m[1], strings.TrimSpace(h)) {
					return nil
				}
			}
		}
		if len(hosts) == 0 {
			return badAnswer("must not have links or web addresses; name a file by its path")
		}
		return badAnswer("may link only to https addresses of %s; name a file by its path", strings.Join(hosts, ", "))
	}
	image, html := badAnswer("must not have images"), badAnswer("must not have HTML; put code between backticks")

	src := []byte(answer)
	plain := bytes.Clone(src) // without what is code
	blank := func(from, to int) {
		for i := from; i < to; i++ {
			if plain[i] != '\n' {
				plain[i] = ' '
			}
		}
	}
	pc := parser.NewContext()
	doc := markdown.Parse(text.NewReader(src), parser.WithContext(pc))
	err := ast.Walk(doc, func(n ast.Node, enter bool) (ast.WalkStatus, error) {
		if !enter {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Image:
			return ast.WalkStop, image
		case *ast.RawHTML, *ast.HTMLBlock:
			return ast.WalkStop, html
		case *ast.Link:
			if err := link(string(n.Destination)); err != nil {
				return ast.WalkStop, err
			}
		case *ast.AutoLink:
			if err := link(string(n.URL(src))); err != nil {
				return ast.WalkStop, err
			}
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			for i := range n.Lines().Len() {
				s := n.Lines().At(i)
				blank(s.Start, s.Stop)
			}
		case *ast.CodeSpan:
			for c := n.FirstChild(); c != nil; c = c.NextSibling() {
				if t, ok := c.(*ast.Text); ok {
					blank(t.Segment.Start, t.Segment.Stop)
				}
			}
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		return err
	}
	for _, r := range pc.References() {
		if err := link(string(r.Destination())); err != nil {
			return err
		}
	}
	rest := string(plain)
	if strings.Contains(rest, "![") {
		return image
	}
	for _, m := range reTag.FindAllStringIndex(rest, -1) {
		if !strings.HasPrefix(strings.ToLower(rest[m[0]:]), "<https://") { // an address, which is looked at below
			return html
		}
	}
	for _, a := range reAddress.FindAllString(rest, -1) {
		// What closes a link or ends a sentence is not part of the address.
		if i := strings.IndexAny(a, ")]\"'`|*"); i >= 0 {
			a = a[:i]
		}
		if err := link(strings.TrimRight(a, ".,;:!?")); err != nil {
			return err
		}
	}
	return nil
}

// reference names a recorded read to the asker, by the repository's public label.
func reference(label, path string, from, to int64) string {
	switch {
	case from <= 0:
		return label + ":" + path
	case from == to:
		return fmt.Sprintf("%s:%s#L%d", label, path, from)
	}
	return fmt.Sprintf("%s:%s#L%d-L%d", label, path, from, to)
}
