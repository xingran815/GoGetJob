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

func TestHTMLToLines(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain text", "no tags", "no tags"},
		{"list items get bullets", "<ul><li>One</li><li>Two</li></ul>", "• One\n• Two"},
		{"list item with attributes", `<li class="x">One</li>`, "• One"},
		{"blocks become lines", "<div>A</div><p>B</p>C<br>D<br/>E", "A\nB\nC\nD\nE"},
		{"inline tags vanish", "<p><b>Go</b> and <span style=\"x\">C++</span></p>", "Go and C++"},
		{"unescaped once: &lt; stays text", "<li>&lt;1ms latency</li><li>&gt; 50 miles</li>", "• <1ms latency\n• > 50 miles"},
		{"ampersand", "Go &amp; C++", "Go & C++"},
		{"nbsp lines dropped", "<div>A</div><div>&nbsp;</div><div>B</div>", "A\nB"},
		{"bullets already in text", "<div><p>• One</p><p>• Two</p></div>", "• One\n• Two"},
		{"lone bullet dropped", "<li></li><li>x</li>", "• x"},
		{"empty", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := htmlToLines(tc.in); got != tc.want {
				t.Errorf("htmlToLines(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
