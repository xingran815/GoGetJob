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

		// --- <br> with attributes is a new line too (#31, point 3) ---
		{"<br> with a single-quoted attribute", "Job Description<br aria-hidden='true'>We are looking", "Job Description\nWe are looking"},
		{"<br> with a style attribute", `Tasks<br style="a:b">Build`, "Tasks\nBuild"},
		{"<br/> with a class attribute", `Tasks<br class="x"/>Build`, "Tasks\nBuild"},
		{"<br /> with a space", "Tasks<br />Build", "Tasks\nBuild"},
		{"<BR> in upper case with an attribute", `Tasks<BR CLEAR="all">Build`, "Tasks\nBuild"},
		{"<br> with a > inside a quoted attribute", `Tasks<br data-x="a>b">Build`, "Tasks\nBuild"},
		{"<br> with a line end before >", "Tasks<br\n>Build", "Tasks\nBuild"},
		{"<brx> is not a line break", "Tasks<brx>Build", "TasksBuild"},

		{"inline tags vanish", "<p><b>Go</b> and <span style=\"x\">C++</span></p>", "Go and C++"},
		{"unescaped once: &lt; stays text", "<li>&lt;1ms latency</li><li>&gt; 50 miles</li>", "• <1ms latency\n• > 50 miles"},
		{"ampersand", "Go &amp; C++", "Go & C++"},
		{"nbsp lines dropped", "<div>A</div><div>&nbsp;</div><div>B</div>", "A\nB"},
		{"bullets already in text", "<div><p>• One</p><p>• Two</p></div>", "• One\n• Two"},
		{"lone bullet dropped", "<li></li><li>x</li>", "• x"},
		{"<link> is not a list item", `<link rel="x">text<li>One</li>`, "text\n• One"},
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

// ---------------------------------------------------------------------------
// A ">" inside a quoted attribute value is NOT the end of the tag.
//
// Real case (CoreWeave "Revenue Accounting Manager", 2026-11-28): HTML pasted
// from an AI chat app carries CSS class names like "[&_>_*]:min-w-0". The
// old pattern ended the tag at that ">", so `_*]:min-w-0 gap-3">` was
// stored as job text. 7 of 1,720 jobs were affected.
// ---------------------------------------------------------------------------

func TestHTMLToText_QuotedGreaterThan(t *testing.T) {
	tests := []struct {
		name string
		in   string // escaped twice, as Greenhouse sends it
		want string
	}{
		{
			name: "real CoreWeave snippet",
			in: "&lt;div class=&quot;standard-markdown grid-cols-1 grid [&amp;amp;_&gt;_*]:min-w-0 gap-3&quot;&gt;" +
				"&lt;h2&gt;What You'll Do:&lt;/h2&gt;&lt;/div&gt;",
			want: "What You'll Do:",
		},
		{
			name: "single-quoted attribute",
			in:   "&lt;a title='a &gt; b' href='x'&gt;link&lt;/a&gt;",
			want: "link",
		},
		{
			name: "several quoted > in one tag",
			in:   "&lt;span data-a=&quot;&gt;&quot; data-b=&quot;&gt;&gt;&quot;&gt;ok&lt;/span&gt;",
			want: "ok",
		},
		{
			name: "text < and > outside tags still work",
			in:   "&lt;p&gt;latency &amp;lt; 1ms &amp;amp; uptime &amp;gt; 99%&lt;/p&gt;",
			want: "latency < 1ms & uptime > 99%",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := htmlToText(tc.in); got != tc.want {
				t.Errorf("htmlToText(%q)\n got  %q\n want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestHTMLToLines_QuotedGreaterThan(t *testing.T) {
	tests := []struct {
		name string
		in   string // escaped once, as Lever sends it
		want string
	}{
		{
			name: "block tag with quoted >",
			in:   `<div class="grid [&amp;_>_*]:min-w-0 gap-3"><p>What You'll Do</p></div>`,
			want: "What You'll Do",
		},
		{
			name: "list item with quoted >",
			in:   `<ul><li title='a > b'>One</li><li>Two</li></ul>`,
			want: "• One\n• Two",
		},
		{
			name: "inline tag with quoted >",
			in:   `<p>Run <span class="[&>*]:x">NCCL</span> tests</p>`,
			want: "Run NCCL tests",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := htmlToLines(tc.in); got != tc.want {
				t.Errorf("htmlToLines(%q)\n got  %q\n want %q", tc.in, got, tc.want)
			}
		})
	}
}
