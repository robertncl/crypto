package num

import (
	"math"
	"testing"
)

func TestParseRejectsMalformed(t *testing.T) {
	for _, s := range []string{
		"--5", "+-5", "-+5", "1.-5", "1.+5", "1.2.3", ".", "-", "-.", "1 2", "1e5",
		"0x10", "1_000", "1.123456789xyz", "NaN", "Inf", "١",
		"92233720368.54775808", "92233720369", "99999999999999999999999",
	} {
		if d, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) = %s, want an error", s, d)
		}
	}
}

func TestParseAccepted(t *testing.T) {
	for s, want := range map[string]int64{
		"0": 0, "-0": 0, "5.": 5 * Scale, ".5": Scale / 2, "+1.5": 3 * Scale / 2, " 7 ": 7 * Scale,
		"0.00000001": 1, "-0.00000001": -1, "1.999999999": 199999999, "000123": 123 * Scale,
		"92233720368.54775807": math.MaxInt64, "-92233720368.54775807": -math.MaxInt64,
	} {
		if d, err := Parse(s); err != nil || d.Raw() != want {
			t.Errorf("Parse(%q) = %d, %v; want %d", s, d.Raw(), err, want)
		}
	}
}

func FuzzStringParseRoundTrip(f *testing.F) {
	for _, v := range []int64{0, 1, -1, Scale, 10, 123456789, math.MaxInt64, -math.MaxInt64} {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, raw int64) {
		if raw == math.MinInt64 {
			return // outside the symmetric Dec range
		}
		d := FromRaw(raw)
		got, err := Parse(d.String())
		if err != nil || got != d {
			t.Fatalf("raw %d -> %q -> %d, %v", raw, d.String(), got.Raw(), err)
		}
	})
}

func BenchmarkParse(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		_, _ = Parse("95012.34567")
	}
}

func BenchmarkMarshalJSON(b *testing.B) {
	b.ReportAllocs()
	d := MustParse("95012.34567")
	for b.Loop() {
		_, _ = d.MarshalJSON()
	}
}
