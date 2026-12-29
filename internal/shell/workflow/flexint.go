package workflow

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// FlexInt accepts either a JSON integer or a quoted integer string so LLM
// tool calls that stringify numbers still decode cleanly.
type FlexInt int64

// Int64 returns the underlying int64 value.
func (f FlexInt) Int64() int64 { return int64(f) }

// Int returns the value narrowed to int.
func (f FlexInt) Int() int { return int(f) }

// UnmarshalJSON parses a JSON number or numeric string.
func (f *FlexInt) UnmarshalJSON(data []byte) error {
	var i int64
	if err := json.Unmarshal(data, &i); err == nil {
		*f = FlexInt(i)
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid integer string %q: %w", s, err)
		}
		*f = FlexInt(v)
		return nil
	}
	return fmt.Errorf("cannot unmarshal flexint value as integer: %s", string(data))
}
