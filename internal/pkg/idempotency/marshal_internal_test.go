package idempotency

import "testing"

// TestMarshalCanonicalJSONPanicsOnUnmarshalableValue proves the encode
// failure guard trips on values the JSON decoder can never produce, which
// is why it is a panic rather than a returned data error.
func TestMarshalCanonicalJSONPanicsOnUnmarshalableValue(t *testing.T) {
	t.Parallel()

	defer func() {
		if recover() == nil {
			t.Fatal("marshalCanonicalJSON(unmarshalable value) did not panic")
		}
	}()
	marshalCanonicalJSON(map[string]any{"bad": make(chan int)}, false)
}
