package probe

import (
	"slices"
	"testing"
)

func TestAccessKeyNamesAreNotMasked(t *testing.T) {
	s := &Secrets{ObjectStoreURL: "s3://materialize:sekrit@materialize/mz?endpoint=http%3A%2F%2Fh&region=r", RestoreAccessKeyID: "AKIA0123456789ABCDEF", RestoreSecretAccessKey: "other"}
	got := s.Sensitive()
	if slices.Contains(got, "materialize") {
		t.Error("a plain name is masked, which blanks that word all over the report")
	}
	for _, v := range []string{"sekrit", "materialize:sekrit", "other", "AKIA0123456789ABCDEF"} {
		if !slices.Contains(got, v) {
			t.Errorf("%q is not masked", v)
		}
	}
}
