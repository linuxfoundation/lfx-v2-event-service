// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package registration

import (
	"regexp"
	"strings"

	"golang.org/x/net/html"
)

var (
	// hiddenElements hold text that is not shown.
	hiddenElements = map[string]bool{"script": true, "style": true, "template": true, "noscript": true,
		"iframe": true, "object": true}
	// blockElements start a new line.
	blockElements = map[string]bool{"address": true, "article": true, "blockquote": true, "br": true, "div": true,
		"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true, "li": true, "ol": true, "p": true,
		"section": true, "table": true, "tr": true, "ul": true}
	blankLines = regexp.MustCompile(`\n{3,}`)
)

// plainText is the shown text of a description, which may hold HTML, with a
// line break where a block starts or ends. No markup is kept.
func plainText(s string) string {
	z := html.NewTokenizer(strings.NewReader(s))
	var b strings.Builder
	hidden := 0
	for {
		kind := z.Next()
		switch kind {
		case html.ErrorToken:
			lines := strings.Split(b.String(), "\n")
			for i, line := range lines {
				lines[i] = strings.Join(strings.Fields(line), " ")
			}
			return strings.TrimSpace(blankLines.ReplaceAllString(strings.Join(lines, "\n"), "\n\n"))
		case html.TextToken:
			if hidden == 0 {
				b.Write(z.Text())
			}
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, _ := z.TagName()
			if hiddenElements[string(name)] {
				if kind == html.StartTagToken {
					hidden++
				} else if kind == html.EndTagToken && hidden > 0 {
					hidden--
				}
			}
			if blockElements[string(name)] {
				b.WriteByte('\n')
			}
		}
	}
}
