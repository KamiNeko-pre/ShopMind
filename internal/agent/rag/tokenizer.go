package rag

import (
	"sort"
	"strings"
	"unicode"
)

// BuildSearchText normalizes and joins multiple text parts into a space-separated
// token string for storage in knowledge_chunks.search_text.
func BuildSearchText(parts ...string) string {
	tokens := TokenizeQuery(strings.Join(parts, " "))
	return strings.Join(tokens, " ")
}

// NormalizeSKUCode normalizes a SKU or product code into space-separated tokens
// (preserving both combined and segmented forms for hyphenated codes).
func NormalizeSKUCode(code string) string {
	tokens := TokenizeQuery(code)
	return strings.Join(tokens, " ")
}

// TokenizeQuery produces deduplicated, stable-ordered tokens safe for PostgreSQL
// to_tsquery('simple', ...). Only [a-z0-9\p{Han}]+ tokens are emitted; empty or
// punctuation-only input returns an empty slice.
func TokenizeQuery(query string) []string {
	if strings.TrimSpace(query) == "" {
		return nil
	}

	lower := strings.ToLower(query)

	var result []string
	seen := make(map[string]struct{})
	add := func(tok string) {
		if tok == "" {
			return
		}
		if _, ok := seen[tok]; ok {
			return
		}
		seen[tok] = struct{}{}
		result = append(result, tok)
	}

	var asciiBuf strings.Builder
	var hanRunes []rune

	flushASCII := func() {
		if asciiBuf.Len() == 0 {
			return
		}
		chunk := asciiBuf.String()
		asciiBuf.Reset()

		if !strings.ContainsRune(chunk, '-') {
			add(chunk)
			return
		}
		parts := splitNonEmpty(chunk, '-')
		if len(parts) == 0 {
			return
		}
		if len(parts) > 1 {
			add(strings.Join(parts, ""))
		}
		for _, part := range parts {
			add(part)
		}
	}

	flushHan := func() {
		switch len(hanRunes) {
		case 0:
			return
		case 1:
			add(string(hanRunes[0]))
		default:
			for i := 0; i+1 < len(hanRunes); i++ {
				add(string(hanRunes[i : i+2]))
			}
		}
		hanRunes = hanRunes[:0]
	}

	for _, r := range lower {
		switch {
		case isASCIIAlphaNum(r) || r == '-':
			flushHan()
			asciiBuf.WriteRune(r)
		case isHan(r):
			flushASCII()
			hanRunes = append(hanRunes, r)
		default:
			flushASCII()
			flushHan()
		}
	}
	flushASCII()
	flushHan()

	return result
}

func isASCIIAlphaNum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
}

func isHan(r rune) bool {
	return unicode.Is(unicode.Han, r)
}

func splitNonEmpty(s string, sep rune) []string {
	raw := strings.Split(s, string(sep))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// BuildSelectiveTSQuery constructs a higher-selectivity PostgreSQL tsquery to avoid
// wide single-bigram OR fanout on large tables:
//   - If the query contains alphanumeric SKU/model code tokens (e.g. "wh1000xm5"),
//     search only those code tokens first.
//   - Otherwise, if the query contains contiguous CJK runs of length >= 3, pair
//     adjacent bigrams as "(b_i & b_{i+1})" (3-character phrase matches) alongside
//     non-trivial ASCII words.
//   - Returns "" when no stricter form applies (e.g. short 1-2 char or pure ASCII queries),
//     signaling the caller to run the standard OR query directly.
func BuildSelectiveTSQuery(query string) string {
	if strings.TrimSpace(query) == "" {
		return ""
	}
	if codeSet := extractAlphanumericCodeTokens(query); len(codeSet) > 0 {
		codes := make([]string, 0, len(codeSet))
		for tok := range codeSet {
			codes = append(codes, tok)
		}
		sort.Strings(codes)
		return strings.Join(codes, " | ")
	}

	lower := strings.ToLower(query)
	var clauses []string
	seen := make(map[string]struct{})
	hasHanPair := false
	add := func(c string) {
		if c == "" {
			return
		}
		if _, ok := seen[c]; ok {
			return
		}
		seen[c] = struct{}{}
		clauses = append(clauses, c)
	}

	var asciiBuf strings.Builder
	var hanRunes []rune

	flushASCII := func() {
		if asciiBuf.Len() == 0 {
			return
		}
		chunk := asciiBuf.String()
		asciiBuf.Reset()
		parts := splitNonEmpty(chunk, '-')
		if len(parts) > 1 {
			joined := strings.Join(parts, "")
			if len(joined) >= 2 {
				add(joined)
			}
		}
		for _, p := range parts {
			if len(p) >= 2 {
				add(p)
			}
		}
	}

	flushHan := func() {
		if len(hanRunes) >= 3 {
			for i := 0; i+2 < len(hanRunes); i++ {
				b1 := string(hanRunes[i : i+2])
				b2 := string(hanRunes[i+1 : i+3])
				add("(" + b1 + " & " + b2 + ")")
				hasHanPair = true
			}
		}
		hanRunes = hanRunes[:0]
	}

	for _, r := range lower {
		switch {
		case isASCIIAlphaNum(r) || r == '-':
			flushHan()
			asciiBuf.WriteRune(r)
		case isHan(r):
			flushASCII()
			hanRunes = append(hanRunes, r)
		default:
			flushASCII()
			flushHan()
		}
	}
	flushASCII()
	flushHan()

	if !hasHanPair || len(clauses) == 0 {
		return ""
	}
	return strings.Join(clauses, " | ")
}
