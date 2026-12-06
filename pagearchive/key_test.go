package pagearchive

import "testing"

func TestCanonicalURLNormalizesAddress(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "scheme host case query order fragment",
			in:   "HTTPS://Example.COM/a/../b?z=9&a=1#section",
			want: "https://example.com/b?a=1&z=9",
		},
		{
			name: "explicit port retained and host lowercased",
			in:   "http://Example.COM:8080/a",
			want: "http://example.com:8080/a",
		},
		{
			name: "default https port stays",
			in:   "https://example.com/a",
			want: "https://example.com/a",
		},
		{
			name: "chinese path preserved",
			in:   "https://content.example/文章/1001",
			want: "https://content.example/%E6%96%87%E7%AB%A0/1001",
		},
		{
			name: "trailing slash cleaned",
			in:   "https://content.example/articles/",
			want: "https://content.example/articles",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := CanonicalURL(tc.in)
			if err != nil {
				t.Fatalf("CanonicalURL returned error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("CanonicalURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestCanonicalURLRejectsInvalid(t *testing.T) {
	for _, in := range []string{"", "   ", "/relative/path", "not-a-url", "://nohost"} {
		if _, err := CanonicalURL(in); err == nil {
			t.Fatalf("expected error for %q", in)
		}
	}
}

func TestRecordFileNameStableAndKeyed(t *testing.T) {
	key := MustCanonicalURL("https://example.com/a/1")
	first := RecordFileName(key)
	second := RecordFileName(MustCanonicalURL("https://EXAMPLE.com/a/1"))
	if first != second {
		t.Fatalf("record file name not stable across normalization: %q vs %q", first, second)
	}
	if first != RecordFileName(key) {
		t.Fatal("record file name is not deterministic")
	}
	if RecordFileName("https://example.com/a/1") == RecordFileName("https://example.com/a/2") {
		t.Fatal("different keys must map to different record files")
	}
	if ChecksumHTML("abc") != ChecksumHTML("abc") {
		t.Fatal("checksum not deterministic")
	}
}
