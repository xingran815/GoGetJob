package source

import "testing"

func TestHTMLToText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain text", "no tags", "no tags"},
		{"escaped html", "&lt;p&gt;Hi&lt;/p&gt;", "Hi"},
		{"double-escaped ampersand", "Build &amp;amp; run", "Build & run"},
		{"text after closing tag", "<p>Hi</p>tail", "Hi tail"},
		{"adjacent tags", "<p>Hi</p><b>Bye</b>", "Hi Bye"},
		{"line break tag", "x <br> y", "x y"},
		{"newlines and indentation", "<ul>\n  <li>One</li>\n  <li>Two</li>\n</ul>", "One Two"},
		{"tag with attributes", `<a href="https://x.com" class="link">link</a>`, "link"},
		{"empty", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := htmlToText(tc.in); got != tc.want {
				t.Errorf("htmlToText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
