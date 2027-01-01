package protocol

import "testing"

// Every named pin is in the table, once.
func TestPinTableCoversNamedPins(t *testing.T) {
	seen := map[int]int{}
	for _, info := range PinTable {
		seen[info.Pin]++
		if info.Name == "" || info.Meaning == "" || info.Type == "" {
			t.Errorf("pin %d incomplete: %+v", info.Pin, info)
		}
	}
	for pin := range pinNames {
		if seen[pin] != 1 {
			t.Errorf("pin %d (%s) appears %d times in PinTable", pin, PinName(pin), seen[pin])
		}
	}
	for pin, n := range seen {
		if n != 1 {
			t.Errorf("pin %d appears %d times", pin, n)
		}
	}
	if got := LookupPin(99); got.Name != "pin_99" || got.Kind != KindUnknown {
		t.Errorf("LookupPin(99) = %+v", got)
	}
}
