package query

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"
	"unicode/utf8"
)

// Result is the structured output of execute_sql.
type Result struct {
	Columns         []string `json:"columns"`
	Rows            [][]any  `json:"rows"`
	RowCount        int      `json:"row_count"`
	ExecutionTimeMS int64    `json:"execution_time_ms"`
	Truncated       bool     `json:"truncated"`
	// TruncatedReason is "max_rows" or "max_bytes" when Truncated is true.
	TruncatedReason string `json:"truncated_reason,omitempty"`
}

const (
	TruncatedMaxRows  = "max_rows"
	TruncatedMaxBytes = "max_bytes"
)

// normalize converts a driver value into something JSON can carry without losing
// meaning: exact decimals stay strings, NaN/Inf become strings, binary becomes base64,
// json/jsonb is embedded as JSON, times are formatted per their column type.
func normalize(v any, dbType string) any {
	switch x := v.(type) {
	case nil:
		return nil
	case bool, string, int64, int32, int16, int8, int:
		return x
	case float64:
		return finiteOrString(x, 64)
	case float32:
		return finiteOrString(float64(x), 32)
	case time.Time:
		switch dbType {
		case "DATE":
			return x.Format(time.DateOnly)
		case "TIMESTAMP":
			return x.Format("2006-01-02T15:04:05.999999")
		default:
			return x.Format(time.RFC3339Nano)
		}
	case []byte:
		switch dbType {
		case "JSON", "JSONB":
			if json.Valid(x) {
				return json.RawMessage(append([]byte(nil), x...))
			}
		case "BYTEA":
			return base64.StdEncoding.EncodeToString(x)
		}
		if utf8.Valid(x) {
			return string(x)
		}
		return base64.StdEncoding.EncodeToString(x)
	default:
		return fmt.Sprint(x)
	}
}

func finiteOrString(f float64, bits int) any {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return strconv.FormatFloat(f, 'g', -1, bits)
	}
	return f
}
