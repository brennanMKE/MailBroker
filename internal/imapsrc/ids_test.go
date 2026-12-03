package imapsrc

import "testing"

// TestMessageSourceID: the IDs an account switched from the Gmail API
// (issue 0038) is re-keyed to must be the ones the Source gives.
func TestMessageSourceID(t *testing.T) {
	for in, want := range map[string]string{
		"<Hull1@Boatyard.com>":     "mid:hull1@boatyard.com",
		" <a@b> (comment) ":        "mid:a@b",
		"":                         "",
		"no id here":               "",
		"<first@x> <second@x>":     "mid:first@x",
		"bare@example.com":         "mid:bare@example.com",
		"<CAF=x+y@mail.gmail.com>": "mid:caf=x+y@mail.gmail.com",
	} {
		if got := MessageSourceID(in); got != want {
			t.Errorf("MessageSourceID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGmailAPIThreadSourceID(t *testing.T) {
	for in, want := range map[string]string{
		"18c2f0a1b2c3d4e5":  "native:1784252979671717093",
		"18C2F0A1B2C3D4E5":  "native:1784252979671717093",
		"1":                 "native:1",
		"ffffffffffffffff":  "native:18446744073709551615",
		"":                  "",
		"t-boat":            "",
		"msgid:a@b":         "",
		"native:123":        "",
		"118c2f0a1b2c3d4e5": "", // more than 64 bits
		"+1":                "",
	} {
		if got := GmailAPIThreadSourceID(in); got != want {
			t.Errorf("GmailAPIThreadSourceID(%q) = %q, want %q", in, got, want)
		}
	}
}
