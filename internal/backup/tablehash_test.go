package backup

import "testing"

func TestCompareTableHashes(t *testing.T) {
	source := map[string]TableHash{"public.a": {Rows: 1, Hash: "1"}, "public.b": {Rows: 2, Hash: "2"}}
	if diffs := CompareTableHashes(source, source); len(diffs) != 0 {
		t.Fatalf("identical: %v", diffs)
	}
	restored := map[string]TableHash{"public.a": {Rows: 1, Hash: "9"}, "public.c": {Rows: 0, Hash: "0"}}
	if diffs := CompareTableHashes(source, restored); len(diffs) != 3 { // a differs, b missing, c extra
		t.Fatalf("diffs %v", diffs)
	}
}
