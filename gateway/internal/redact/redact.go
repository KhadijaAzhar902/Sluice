// Package redact masks personal data in prompts before they leave the gateway and
// puts the original values back into the model's answer. The upstream only ever sees
// placeholders such as [EMAIL_1]; the same value always gets the same placeholder
// within one request, so the model can still refer to it consistently.
package redact

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Kind of personal data.
type Kind string

const (
	Email Kind = "email"
	Card  Kind = "card"
	SSN   Kind = "ssn"
	Phone Kind = "phone"
	IPv4  Kind = "ipv4"
)

// AllKinds in the order they are applied: specific patterns before broad ones.
var AllKinds = []Kind{Email, Card, SSN, IPv4, Phone}

var patterns = map[Kind]*regexp.Regexp{
	Email: regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9\-]+(?:\.[A-Za-z0-9\-]+)*\.[A-Za-z]{2,}`),
	Card:  regexp.MustCompile(`\b\d(?:[ \-]?\d){12,18}\b`),
	SSN:   regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`),
	IPv4:  regexp.MustCompile(`\b(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b`),
	Phone: regexp.MustCompile(`(?:\+\d{1,3}[ .\-]?)?(?:\(\d{1,4}\)[ .\-]?)?\d{2,4}[ .\-]\d{3,4}(?:[ .\-]\d{2,4})?`),
}

// placeholderRE matches placeholders this package produces.
var placeholderRE = regexp.MustCompile(`\[(EMAIL|CARD|SSN|PHONE|IPV4)_\d+\]`)

// Redactor applies a fixed set of kinds.
type Redactor struct {
	kinds []Kind
}

// New returns a redactor for the given kinds (all kinds if empty). Unknown kinds are
// an error so that a typo in configuration does not silently disable masking.
func New(kinds []string) (*Redactor, error) {
	if len(kinds) == 0 {
		return &Redactor{kinds: AllKinds}, nil
	}
	var out []Kind
	for _, k := range AllKinds {
		if slices.Contains(kinds, string(k)) {
			out = append(out, k)
		}
	}
	for _, k := range kinds {
		if _, ok := patterns[Kind(k)]; !ok {
			return nil, fmt.Errorf("unknown redaction kind %q", k)
		}
	}
	return &Redactor{kinds: out}, nil
}

// Session holds the placeholder mapping for one request.
type Session struct {
	r        *Redactor
	byValue  map[string]string
	byHolder map[string]string
	counts   map[Kind]int
}

// Session starts a new mapping.
func (r *Redactor) Session() *Session {
	return &Session{r: r, byValue: map[string]string{}, byHolder: map[string]string{}, counts: map[Kind]int{}}
}

// Counts returns how many distinct values of each kind were masked.
func (s *Session) Counts() map[Kind]int { return s.counts }

// Empty reports whether nothing was masked.
func (s *Session) Empty() bool { return len(s.byValue) == 0 }

// Mask replaces personal data in text with placeholders.
func (s *Session) Mask(text string) string {
	for _, k := range s.r.kinds {
		text = patterns[k].ReplaceAllStringFunc(text, func(v string) string {
			if placeholderRE.MatchString(v) {
				return v
			}
			if !valid(k, v) {
				return v
			}
			if h, ok := s.byValue[v]; ok {
				return h
			}
			s.counts[k]++
			h := fmt.Sprintf("[%s_%d]", strings.ToUpper(string(k)), s.counts[k])
			s.byValue[v] = h
			s.byHolder[h] = v
			return h
		})
	}
	return text
}

// Restore puts original values back in place of placeholders.
func (s *Session) Restore(text string) string {
	if len(s.byHolder) == 0 {
		return text
	}
	return placeholderRE.ReplaceAllStringFunc(text, func(h string) string {
		if v, ok := s.byHolder[h]; ok {
			return v
		}
		return h
	})
}

func valid(k Kind, v string) bool {
	switch k {
	case Card:
		return luhn(v)
	case Phone:
		return digits(v) >= 9
	}
	return true
}

func digits(v string) int {
	n := 0
	for _, c := range v {
		if c >= '0' && c <= '9' {
			n++
		}
	}
	return n
}

// luhn checks a card number's checksum, ignoring spaces and dashes.
func luhn(v string) bool {
	sum, double, n := 0, false, 0
	for i := len(v) - 1; i >= 0; i-- {
		c := v[i]
		if c < '0' || c > '9' {
			continue
		}
		d := int(c - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
		n++
	}
	return n >= 13 && sum%10 == 0
}

// StreamRestorer restores placeholders in a streamed answer, where a placeholder may
// be split across chunks. It holds back text from an unmatched "[" until the
// placeholder is complete or clearly is not one.
type StreamRestorer struct {
	s   *Session
	buf strings.Builder
}

// maxPlaceholder is longer than any placeholder we produce.
const maxPlaceholder = 24

// Stream returns a restorer for streamed text.
func (s *Session) Stream() *StreamRestorer { return &StreamRestorer{s: s} }

// Write takes the next chunk and returns the text that is safe to emit now.
func (r *StreamRestorer) Write(chunk string) string {
	r.buf.WriteString(chunk)
	text := r.buf.String()
	cut := len(text)
	if i := strings.LastIndexByte(text, '['); i >= 0 && !strings.Contains(text[i:], "]") && len(text)-i < maxPlaceholder {
		cut = i
	}
	out := r.s.Restore(text[:cut])
	r.buf.Reset()
	r.buf.WriteString(text[cut:])
	return out
}

// Flush returns whatever is still held back at the end of the stream.
func (r *StreamRestorer) Flush() string {
	out := r.s.Restore(r.buf.String())
	r.buf.Reset()
	return out
}
