package speedtest

import (
	"bytes"
	"encoding/json"
	"log/slog"
)

func jsonUnmarshal(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	return dec.Decode(v)
}

func logWarn(msg string) { slog.Warn(msg) }
