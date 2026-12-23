package ws

import "testing"

type countingPayload struct{ encoded *int }

func (p countingPayload) MarshalJSON() ([]byte, error) { *p.encoded++; return []byte("1"), nil }

func TestPublishSkipsTopicsWithoutSubscribers(t *testing.T) {
	h := NewHub()
	encoded := 0
	h.Publish("depth:X", countingPayload{&encoded})
	if encoded != 0 || h.HasSubscribers("depth:X") {
		t.Fatalf("encoded %d messages for an idle topic", encoded)
	}

	c := newTestClient()
	h.subscribe(c, "depth:X")
	h.Publish("depth:X", countingPayload{&encoded})
	if encoded != 1 || len(c.send) != 1 {
		t.Fatalf("encoded=%d delivered=%d, want 1/1", encoded, len(c.send))
	}
	h.remove(c)
	if h.HasSubscribers("depth:X") {
		t.Error("topic still has subscribers after the last one left")
	}
}
