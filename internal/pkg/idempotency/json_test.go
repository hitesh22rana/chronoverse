package idempotency_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/hitesh22rana/chronoverse/internal/pkg/idempotency"
)

func TestCanonicalJSON(t *testing.T) {
	canonical, err := idempotency.CanonicalJSON(`{"z":1.0,"a":[2,1]}`)
	if err != nil {
		t.Fatal(err)
	}
	if string(canonical) != `{"a":[2,1],"z":1.0}` {
		t.Fatalf("canonical JSON = %s", canonical)
	}
	if _, err = idempotency.CanonicalJSON(`{"outer":{"same":1,"same":2}}`); err == nil {
		t.Fatal("duplicate nested key was accepted")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failure") }

func TestCanonicalJSONSurrogateEscapes(t *testing.T) {
	t.Parallel()

	valid := []struct{ in, want string }{
		{`{"a":"\uD83D\uDE00"}`, `{"a":"😀"}`},
		{`{"a":"\\uD800"}`, `{"a":"\\uD800"}`},
		{`{"a":"é"}`, `{"a":"é"}`},
	}
	for _, tc := range valid {
		canonical, err := idempotency.CanonicalJSON(tc.in)
		if err != nil {
			t.Fatalf("CanonicalJSON(%s) error = %v, want success", tc.in, err)
		}
		if string(canonical) != tc.want {
			t.Fatalf("CanonicalJSON(%s) = %s, want %s", tc.in, canonical, tc.want)
		}
	}

	invalid := []string{
		`{"a":"x\ud800b"}`,
		`{"a":"\ud800\u0041"}`,
		`{"a":"\udc00"}`,
		`{"a":"\u00G1"}`,
		`{"a":"\u00`,
		`{"a":"\ud800\`,
		`{"a":"x\`,
	}
	for _, in := range invalid {
		if _, err := idempotency.CanonicalJSON(in); err == nil {
			t.Fatalf("CanonicalJSON(%s) accepted malformed surrogate escape", in)
		}
		if _, err := idempotency.CanonicalJSONWithoutHTMLEscaping(in); err == nil {
			t.Fatalf("CanonicalJSONWithoutHTMLEscaping(%s) accepted malformed surrogate escape", in)
		}
	}

	if err := idempotency.DecodeUniqueJSON(errReader{}, nil); err == nil {
		t.Fatal("DecodeUniqueJSON(failing reader) accepted, want error")
	}
}

func TestCanonicalJSONWithoutHTMLEscaping(t *testing.T) {
	t.Parallel()

	canonical, err := idempotency.CanonicalJSONWithoutHTMLEscaping(`{"z":"<b>&","a":"\u0048i","n":1e2}`)
	if err != nil {
		t.Fatal(err)
	}
	if string(canonical) != `{"a":"Hi","n":1e2,"z":"<b>&"}` {
		t.Fatalf("canonical JSON without HTML escaping = %s", canonical)
	}

	hashed, err := idempotency.CanonicalJSON(`{"z":"<b>&","a":"\u0048i","n":1e2}`)
	if err != nil {
		t.Fatal(err)
	}
	if string(hashed) != `{"a":"Hi","n":1e2,"z":"\u003cb\u003e\u0026"}` {
		t.Fatalf("canonical JSON (hash form) = %s, want HTML-escaped form", hashed)
	}

	if _, err = idempotency.CanonicalJSONWithoutHTMLEscaping(`{"outer":{"same":1,"same":2}}`); err == nil {
		t.Fatal("duplicate nested key was accepted")
	}
}

func TestCanonicalJSONObject(t *testing.T) {
	t.Parallel()

	canonical, err := idempotency.CanonicalJSONObject(`{"z":1.0,"a":[2,1]}`)
	if err != nil {
		t.Fatal(err)
	}
	if string(canonical) != `{"a":[2,1],"z":1.0}` {
		t.Fatalf("canonical JSON object = %s", canonical)
	}

	for _, payload := range []string{`[]`, `"text"`, `null`, `1`, `true`} {
		if _, err = idempotency.CanonicalJSONObject(payload); err == nil {
			t.Fatalf("non-object payload %s was accepted", payload)
		}
	}
}

func TestCanonicalJSONRejectsDeepNesting(t *testing.T) {
	t.Parallel()

	deep := strings.Repeat("[", 101) + strings.Repeat("]", 101)
	if _, err := idempotency.CanonicalJSON(deep); err == nil {
		t.Fatal("deeply nested payload was accepted")
	}

	withinLimit := strings.Repeat("[", 100) + strings.Repeat("]", 100)
	if _, err := idempotency.CanonicalJSON(withinLimit); err != nil {
		t.Fatalf("payload at the nesting limit was rejected: %v", err)
	}
}
