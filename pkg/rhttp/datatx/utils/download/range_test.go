package download

import "testing"

func TestParseRange(t *testing.T) {
	testRange := "bytes=0-"
	size := int64(64)

	resRange, err := ParseRange(testRange, size)
	if err != nil {
		t.Error(err)
	}

	if len(resRange) != 1 {
		t.Error("Expected only one range to be returned")
	}

	singleResRange := resRange[0]
	if singleResRange.Start != 0 || singleResRange.Length != size {
		t.Errorf("Excpected range to start at %d and end at %d; but got %d-%d", 0, size, singleResRange.Start, singleResRange.Length)
	}

}

func TestParseRangeEmptySuffix(t *testing.T) {
	for _, tt := range []struct {
		header string
		size   int64
	}{
		{"bytes=-0", 10},
		{"bytes=-1", 0},
	} {
		if _, err := ParseRange(tt.header, tt.size); err != ErrNoOverlap {
			t.Errorf("ParseRange(%q, %d) returned %v, want ErrNoOverlap", tt.header, tt.size, err)
		}
	}
}
