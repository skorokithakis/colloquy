package protocol

import "testing"

func TestCancellationWireFrames(t *testing.T) {
	message, err := DecodeClient([]byte(`{"type":"input.cancel","data":{"turn":3}}`))
	if err != nil {
		t.Fatal(err)
	}
	cancel, ok := message.(InputCancel)
	if !ok || cancel.Turn != 3 {
		t.Fatalf("decoded %#v", message)
	}

	frame, err := EncodeServer(CancelAvailable{Turn: 4})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(frame), `{"type":"cancel.available","data":{"turn":4}}`; got != want {
		t.Fatalf("frame = %s, want %s", got, want)
	}
}
