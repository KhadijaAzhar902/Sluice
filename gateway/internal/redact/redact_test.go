package redact

import (
	"strings"
	"testing"
)

func TestMaskAndRestoreRoundTrip(t *testing.T) {
	r, _ := New(nil)
	s := r.Session()
	in := "Mail jane.doe@example.co.uk or call +1 415-555-0132. Card 4111 1111 1111 1111, SSN 123-45-6789, host 10.0.0.12. Again jane.doe@example.co.uk."
	masked := s.Mask(in)
	for _, leak := range []string{"jane.doe", "4111", "123-45-6789", "415-555", "10.0.0.12"} {
		if strings.Contains(masked, leak) {
			t.Errorf("masked text still contains %q: %s", leak, masked)
		}
	}
	if strings.Count(masked, "[EMAIL_1]") != 2 {
		t.Errorf("same email should map to the same placeholder: %s", masked)
	}
	if got := s.Restore(masked); got != in {
		t.Fatalf("restore mismatch:\n got %s\nwant %s", got, in)
	}
	c := s.Counts()
	if c[Email] != 1 || c[Card] != 1 || c[SSN] != 1 || c[Phone] != 1 || c[IPv4] != 1 {
		t.Fatalf("counts = %v", c)
	}
}

func TestDoesNotMaskOrdinaryNumbers(t *testing.T) {
	r, _ := New(nil)
	s := r.Session()
	in := "Order 1234567890123 shipped in 2027, version 1.2.3, total 42.50, room 12-34."
	if got := s.Mask(in); got != in {
		t.Fatalf("over-masked: %s", got)
	}
}

func TestKindsAreConfigurable(t *testing.T) {
	r, err := New([]string{"email"})
	if err != nil {
		t.Fatal(err)
	}
	got := r.Session().Mask("a@b.io 123-45-6789")
	if got != "[EMAIL_1] 123-45-6789" {
		t.Fatalf("got %q", got)
	}
	if _, err := New([]string{"emial"}); err == nil {
		t.Fatal("typo in kinds should be an error")
	}
}

func TestStreamRestorerHandlesSplitPlaceholders(t *testing.T) {
	r, _ := New(nil)
	s := r.Session()
	s.Mask("write to bob@example.com")
	var out strings.Builder
	sr := s.Stream()
	for _, chunk := range []string{"Sure, I'll email [EM", "AIL_", "1] today. [not a placeholder", " at all] done ["} {
		out.WriteString(sr.Write(chunk))
	}
	out.WriteString(sr.Flush())
	want := "Sure, I'll email bob@example.com today. [not a placeholder at all] done ["
	if out.String() != want {
		t.Fatalf("got  %q\nwant %q", out.String(), want)
	}
}
