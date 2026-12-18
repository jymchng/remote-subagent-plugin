package obs

import "testing"

func TestTracerSubscribe(t *testing.T) {
	tr := NewTracer("m", nil, 16)
	c, cancel := tr.Subscribe(2)
	tr.Emit(Event{Name: SpanIngress, MsgID: "a"})
	tr.Emit(Event{Name: SpanDelivered, MsgID: "a"})
	tr.Emit(Event{Name: SpanAcked, MsgID: "a"}) // buffer full: dropped, Emit does not block
	if e := <-c; e.Name != SpanIngress || e.Machine != "m" {
		t.Fatalf("first event: %+v", e)
	}
	if e := <-c; e.Name != SpanDelivered {
		t.Fatalf("second event: %+v", e)
	}
	cancel()
	cancel() // twice is harmless
	tr.Emit(Event{Name: SpanIngress})
	select {
	case e := <-c:
		t.Fatalf("event after cancel: %+v", e)
	default:
	}
	if tr.SubscriberCount() != 0 {
		t.Fatal("the last cancel must leave no watcher list")
	}
}
