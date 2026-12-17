package history

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"pgregory.net/rapid"
)

func TestBytePrefilterJSONSpellings(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		term      string
		raw       string
		candidate bool
	}{
		{`"`, `{"text":"say \"hello\""}`, true},
		{`\`, `{"text":"a\\b"}`, true},
		{"\n\t", `{"text":"a\n\tb"}`, true},
		{"a/b/c", `{"text":"a\/b/c"}`, true},
		{"a/b/c", `{"text":"a/b\/c"}`, true},
		{"&<>", `{"text":"&<>"}`, true},
		{"needle", `{"text":"\u006eeedle"}`, true},
		{"needle", `{"text":"n\u0065edle"}`, true},
		{"needle", `{"text":"other\u001b"}`, false},
		{"needle", `{"text":"\ud800\u006eeedle"}`, true},
		{"needle", `{"text":"\udc00\u006eeedle"}`, true},
		{"ss", `{"text":"\u00df"}`, true},
		{"ffi", `{"text":"\ufb03"}`, true},
		{"istanbul", `{"text":"\u0130STANBUL"}`, true},
		{"éneedle", `{"text":"\u00e9need\u006ce"}`, true},
		{"éneedle", `{"text":"other\u00e9"}`, false},
		{"missing", `{"text":"\u00e9\u2022\ud83d\ude00"}`, false},
		{"friction log", `{"text":"Friction LOG"}`, true},
		{"STRASSE", "{\"text\":\"Stra\u00dfe\"}", true},
		{"ffi", "{\"text\":\"\ufb03\"}", true},
		{"istanbul", "{\"text\":\"\u0130STANBUL\"}", true},
		{"\u03c3", "{\"text\":\"\u03c2\"}", true},
		{"\u00e9", `{"text":"\u00e9"}`, true},
		{"\u754c", `{"text":"\u754c"}`, true},
		{"\U0001f600", `{"text":"\ud83d\ude00"}`, true},
		{"missing", `{"text":"ordinary ascii"}`, false},
		{"missing", "{\"text\":\"Stra\u00dfe\"}", false},
	} {
		t.Run(test.term+test.raw, func(t *testing.T) {
			t.Parallel()

			terms, err := compileMatchers([]string{test.term}, Query{})
			if err != nil {
				t.Fatal(err)
			}

			candidate, err := newBytePrefilter(
				terms,
				false,
			).matches(t.Context(), strings.NewReader(test.raw))
			if err != nil || candidate != test.candidate {
				t.Fatalf("candidate=%t want=%t err=%v", candidate, test.candidate, err)
			}
		})
	}
}

func TestBytePrefilterChunkBoundariesAndCancellation(t *testing.T) {
	t.Parallel()

	terms, err := compileMatchers([]string{"first", "needle"}, Query{})
	if err != nil {
		t.Fatal(err)
	}

	filter := newBytePrefilter(terms, false)
	for split := 1; split < len("needle"); split++ {
		body := "first" + strings.Repeat(
			" ",
			prefilterChunkBytes+filter.overlap-len("first")-split,
		) + "needle"

		candidate, err := filter.matches(t.Context(), strings.NewReader(body))
		if err != nil || !candidate {
			t.Fatalf("split=%d candidate=%t err=%v", split, candidate, err)
		}
	}

	candidate, err := filter.matches(t.Context(), strings.NewReader("first only"))
	if err != nil || candidate {
		t.Fatalf("missing second term: candidate=%t err=%v", candidate, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if _, err := filter.matches(
		ctx,
		strings.NewReader("first needle"),
	); !errors.Is(
		err,
		context.Canceled,
	) {
		t.Fatalf("canceled scan: %v", err)
	}

	if _, err := filter.matches(
		t.Context(),
		failingPrefilterReader{},
	); !errors.Is(
		err,
		io.ErrUnexpectedEOF,
	) {
		t.Fatalf("failed read: %v", err)
	}
}

type failingPrefilterReader struct{}

func (failingPrefilterReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestBytePrefilterContainsEveryTextMatch(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		text := rapid.String().Draw(t, "text")
		query := Query{
			CaseSensitive: rapid.Bool().Draw(t, "case sensitive"),
			Word:          rapid.Bool().Draw(t, "word"),
		}
		term := rapid.SampledFrom([]string{text, fold(text), "absent"}).Draw(t, "term")

		terms, err := compileMatchers([]string{term}, query)
		if err != nil {
			t.Fatal(err)
		}

		data, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}

		candidate, err := newBytePrefilter(
			terms,
			false,
		).matches(t.Context(), strings.NewReader(string(data)))
		if err != nil {
			t.Fatal(err)
		}

		normalized := text
		if !query.CaseSensitive {
			normalized = fold(text)
		}

		if terms[0].matches(text, normalized) && !candidate {
			t.Fatalf("prefilter rejected text=%q term=%q", text, term)
		}
	})
}

func TestRegexLiteralAppearsInEveryMatch(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		caseSensitive := rapid.Bool().Draw(t, "case sensitive")
		term := drawRegexTerm(t, 3, !caseSensitive)
		body := rapid.StringOfN(rapid.SampledFrom(regexRunes), 0, 3, -1).Draw(t, "prefix") +
			term.witness +
			rapid.StringOfN(rapid.SampledFrom(regexRunes), 0, 3, -1).Draw(t, "suffix")

		matchers, err := compileMatchers(
			[]string{term.expression},
			Query{Regex: true, CaseSensitive: caseSensitive},
		)
		if err != nil {
			t.Fatalf("compile %q: %v", term.expression, err)
		}

		m := matchers[0]
		if !m.pattern.MatchString(body) {
			t.Fatalf("generator built %q for %q, which does not match", body, term.expression)
		}

		if !strings.Contains(fold(body), fold(m.literal)) {
			t.Fatalf(
				"folded body %q lacks folded literal %q of %q",
				fold(body),
				fold(m.literal),
				term.expression,
			)
		}

		if caseSensitive && !strings.Contains(body, m.literal) {
			t.Fatalf("body %q lacks literal %q of %q", body, m.literal, term.expression)
		}

		normalized := body
		if !caseSensitive {
			normalized = fold(body)
		}

		if len(m.alternatives) > 0 && !slices.ContainsFunc(
			m.alternatives,
			func(alternative string) bool { return strings.Contains(normalized, alternative) },
		) {
			t.Fatalf(
				"body %q lacks every alternative %q of %q",
				body,
				m.alternatives,
				term.expression,
			)
		}

		for _, anyTerm := range []bool{false, true} {
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}

			candidate, err := newBytePrefilter(
				matchers,
				anyTerm,
			).matches(t.Context(), strings.NewReader(string(data)))
			if err != nil || !candidate {
				t.Fatalf("prefilter rejected %q for %q: %v", body, term.expression, err)
			}
		}
	})
}

func TestRegexAlternativesNarrowShortRequiredLiterals(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		expression    string
		caseSensitive bool
		literal       string
		alternatives  []string
	}{
		{"alpha|beta|gamma", false, "", []string{"alpha", "beta", "gamma"}},
		{"foo|bar|baz", false, "", []string{"foo", "bar", "baz"}},
		{"Foo|Bar", true, "", []string{"Foo", "Bar"}},
		{"error|errors|failed", false, "", []string{"error", "failed"}},
		{"(?:retry|backoff) policy", false, " policy", nil},
		{"colou?r", false, "colo", nil},
		{"ab(?:cd|ef)", false, "", []string{"abcd", "abef"}},
		{"a|bc", false, "", []string{"a", "bc"}},
		{"[a-z]+ing|tion", false, "", []string{"ing", "tion"}},
		{`.+x|tion`, false, "", []string{"x", "tion"}},
		{`.+|tion`, false, "", nil},
		{"(?i:foo)|bar", true, "", nil},
	} {
		matchers, err := compileMatchers(
			[]string{test.expression},
			Query{Regex: true, CaseSensitive: test.caseSensitive},
		)
		if err != nil {
			t.Fatal(err)
		}

		if got := matchers[0]; got.literal != test.literal ||
			!slices.Equal(got.alternatives, test.alternatives) {
			t.Errorf(
				"%q: literal=%q alternatives=%q, want %q and %q",
				test.expression,
				got.literal,
				got.alternatives,
				test.literal,
				test.alternatives,
			)
		}
	}
}

func TestBytePrefilterRequiresEveryOrAnyTerm(t *testing.T) {
	t.Parallel()

	terms, err := compileMatchers([]string{"walrus|narwhal", "glacier"}, Query{Regex: true})
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		raw       string
		anyTerm   bool
		candidate bool
	}{
		{`{"text":"narwhal near a glacier"}`, false, true},
		{`{"text":"walrus only"}`, false, false},
		{`{"text":"walrus only"}`, true, true},
		{`{"text":"glacier only"}`, true, true},
		{`{"text":"neither term"}`, true, false},
	} {
		candidate, err := newBytePrefilter(
			terms,
			test.anyTerm,
		).matches(t.Context(), strings.NewReader(test.raw))
		if err != nil || candidate != test.candidate {
			t.Errorf(
				"%s any=%t: candidate=%t want=%t err=%v",
				test.raw,
				test.anyTerm,
				candidate,
				test.candidate,
				err,
			)
		}
	}

	unbounded, err := compileMatchers([]string{"glacier", `\d+`}, Query{Regex: true})
	if err != nil {
		t.Fatal(err)
	}

	candidate, err := newBytePrefilter(
		unbounded,
		true,
	).matches(t.Context(), strings.NewReader(`{"text":"2026"}`))
	if err != nil || !candidate {
		t.Fatalf("any term without literals rejected a file: candidate=%t err=%v", candidate, err)
	}
}

var regexRunes = []rune("abkKsSK" + "ſßẞσςΣθϑϴİıi .")

type regexTerm struct {
	expression string
	witness    string
}

func drawRegexTerm(t *rapid.T, depth int, foldCase bool) regexTerm {
	if depth == 0 {
		return drawRegexLeaf(t, foldCase)
	}

	switch rapid.SampledFrom([]string{"leaf", "concat", "alternate", "repetition", "flags"}).
		Draw(t, "kind") {
	case "leaf":
		return drawRegexLeaf(t, foldCase)
	case "concat":
		left, right := drawRegexTerm(t, depth-1, foldCase), drawRegexTerm(t, depth-1, foldCase)

		return regexTerm{
			expression: left.expression + right.expression,
			witness:    left.witness + right.witness,
		}
	case "alternate":
		left, right := drawRegexTerm(t, depth-1, foldCase), drawRegexTerm(t, depth-1, foldCase)

		witness := left.witness
		if rapid.Bool().Draw(t, "right branch") {
			witness = right.witness
		}

		return regexTerm{
			expression: "(?:" + left.expression + "|" + right.expression + ")",
			witness:    witness,
		}
	case "repetition":
		return drawRegexRepetition(t, depth-1, foldCase)
	}

	nested := rapid.Bool().Draw(t, "nested fold case")

	flag := "(?-i:"
	if nested {
		flag = "(?i:"
	}

	inner := drawRegexTerm(t, depth-1, nested)

	return regexTerm{expression: flag + inner.expression + ")", witness: inner.witness}
}

func drawRegexRepetition(t *rapid.T, depth int, foldCase bool) regexTerm {
	inner := drawRegexTerm(t, depth, foldCase)
	switch rapid.SampledFrom([]string{"optional", "star", "plus", "repeat", "capture"}).
		Draw(t, "repetition") {
	case "optional":
		return regexTerm{
			expression: "(?:" + inner.expression + ")?",
			witness:    inner.witness[:len(inner.witness)*rapid.IntRange(0, 1).Draw(t, "present")],
		}
	case "star":
		return regexTerm{
			expression: "(?:" + inner.expression + ")*",
			witness:    strings.Repeat(inner.witness, rapid.IntRange(0, 2).Draw(t, "copies")),
		}
	case "plus":
		return regexTerm{
			expression: "(?:" + inner.expression + ")+",
			witness:    strings.Repeat(inner.witness, rapid.IntRange(1, 2).Draw(t, "copies")),
		}
	case "repeat":
		return regexTerm{
			expression: "(?:" + inner.expression + "){2}",
			witness:    inner.witness + inner.witness,
		}
	case "capture":
		return regexTerm{expression: "(" + inner.expression + ")", witness: inner.witness}
	}

	return inner
}

func drawRegexLeaf(t *rapid.T, foldCase bool) regexTerm {
	switch rapid.SampledFrom([]string{"literal", "class", "any"}).Draw(t, "leaf kind") {
	case "class":
		member := rapid.SampledFrom([]string{"a", "b"}).Draw(t, "class member")
		return regexTerm{expression: "[ab]", witness: caseVariant(t, member, foldCase)}
	case "any":
		return regexTerm{
			expression: ".",
			witness:    string(rapid.SampledFrom(regexRunes).Draw(t, "any rune")),
		}
	}

	literal := string(rapid.SampledFrom(regexRunes).Draw(t, "literal"))

	return regexTerm{
		expression: regexp.QuoteMeta(literal),
		witness:    caseVariant(t, literal, foldCase),
	}
}

func caseVariant(t *rapid.T, letter string, foldCase bool) string {
	r := []rune(letter)[0]
	if !foldCase {
		return letter
	}

	variants := []rune{r}
	for other := unicode.SimpleFold(r); other != r; other = unicode.SimpleFold(other) {
		variants = append(variants, other)
	}

	return string(rapid.SampledFrom(variants).Draw(t, "case variant"))
}

func TestExcerptWindowPreservesLongMatchedTerm(t *testing.T) {
	t.Parallel()

	longTerm := strings.Repeat("a", 300)
	text := strings.Repeat("p", 80) + longTerm + strings.Repeat("s", 80)

	excerpt := excerptWindow(text, 80, len(longTerm), defaultExcerptRunes)
	if !strings.Contains(excerpt, longTerm) {
		t.Fatalf("excerpt truncated long match: len(excerpt)=%d", len(excerpt))
	}
}
