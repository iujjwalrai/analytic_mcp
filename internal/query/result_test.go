package query

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"
)

func TestNormalize(t *testing.T) {
	ts := time.Date(2026, 11, 5, 14, 30, 0, 123000000, time.FixedZone("IST", 5*3600+1800))
	cases := []struct {
		name   string
		in     any
		dbType string
		want   string // JSON encoding of the normalized value
	}{
		{"null", nil, "TEXT", `null`},
		{"bool", true, "BOOL", `true`},
		{"int", int64(42), "INT8", `42`},
		{"float", 1.5, "FLOAT8", `1.5`},
		{"NaN stays valid JSON", math.NaN(), "FLOAT8", `"NaN"`},
		{"Inf stays valid JSON", math.Inf(1), "FLOAT8", `"+Inf"`},
		{"numeric string kept exact", "61459.00", "NUMERIC", `"61459.00"`},
		{"date", ts, "DATE", `"2026-11-05"`},
		{"timestamp without zone", ts, "TIMESTAMP", `"2026-11-05T14:30:00.123"`},
		{"timestamptz keeps offset", ts, "TIMESTAMPTZ", `"2026-11-05T14:30:00.123+05:30"`},
		{"jsonb embedded", []byte(`{"a":[1,2]}`), "JSONB", `{"a":[1,2]}`},
		{"bytea base64", []byte{0xff, 0x00, 0x10}, "BYTEA", `"/wAQ"`},
		{"text bytes", []byte("héllo"), "TEXT", `"héllo"`},
		{"invalid utf8 bytes", []byte{0xff, 0xfe}, "TEXT", `"//4="`},
		{"other type", struct{ A int }{1}, "UNKNOWN", `"{1}"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(normalize(tc.in, tc.dbType))
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("normalize = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestBindArgs(t *testing.T) {
	args, err := bindArgs([]any{nil, true, "x", 3.0, 2.5, json.Number("7"), json.Number("1.25"), int64(9)})
	if err != nil {
		t.Fatal(err)
	}
	want := []any{nil, true, "x", int64(3), 2.5, int64(7), "1.25", int64(9)}
	for i := range want {
		if args[i] != want[i] {
			t.Errorf("arg %d = %#v, want %#v", i, args[i], want[i])
		}
	}

	var rej *RejectedError
	if _, err := bindArgs([]any{map[string]any{"a": 1}}); !errors.As(err, &rej) {
		t.Errorf("object param = %v, want rejected", err)
	}
	if _, err := bindArgs([]any{[]any{1, 2}}); !errors.As(err, &rej) {
		t.Errorf("array param = %v, want rejected", err)
	}
	if _, err := bindArgs(make([]any, MaxParams+1)); !errors.As(err, &rej) {
		t.Errorf("too many params = %v, want rejected", err)
	}
}

func TestCheckWrapped(t *testing.T) {
	if err := checkWrapped(cursorPrefix+"SELECT 1;", isCursor); err != nil {
		t.Errorf("plain select: %v", err)
	}
	if err := checkWrapped(cursorPrefix+"SELECT 1; DROP TABLE x", isCursor); err == nil {
		t.Error("two statements after wrapping were accepted")
	}
	if err := checkWrapped(costPrefix+"SELECT 1", isCostExplain); err != nil {
		t.Errorf("cost explain: %v", err)
	}
	if err := checkWrapped(costPrefix+"SELECT 1; DROP TABLE x", isCostExplain); err == nil {
		t.Error("two statements after the cost prefix were accepted")
	}
	if err := checkWrapped("EXPLAIN (FORMAT JSON, ANALYZE) SELECT 1", isCostExplain); err == nil {
		t.Error("an EXPLAIN with ANALYZE was accepted as the cost check")
	}
	if err := checkWrapped(costPrefix+"SELECT 1", isCursor); err == nil {
		t.Error("an EXPLAIN was accepted as the cursor statement")
	}
}
