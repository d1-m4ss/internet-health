package settings

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// LoadToken returns the persistent notification token (>= 32 characters), creating or repairing the file atomically.
func LoadToken(dataDir string) (string, error) {
	path := filepath.Join(dataDir, "notify-token")
	for i := 0; i < 3; i++ {
		b, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err // like Python: an unreadable token file stops the start instead of being replaced
		}
		if err == nil && utf8.Valid(b) {
			if t := strings.TrimSpace(string(b)); utf8.RuneCountInString(t) >= 32 {
				return t, nil
			}
		}
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		tmp, err := os.CreateTemp(dataDir, ".notify-token-")
		if err != nil {
			return "", err
		}
		name := tmp.Name()
		_, werr := tmp.WriteString(hex.EncodeToString(buf) + "\n")
		serr := tmp.Sync()
		tmp.Close()
		if werr != nil || serr != nil {
			os.Remove(name)
			return "", errors.Join(werr, serr)
		}
		if _, statErr := os.Stat(path); statErr == nil {
			err = os.Rename(name, path) // an empty or short leftover from an interrupted start
		} else {
			err = os.Link(name, path) // atomic create: loses cleanly to a concurrent starter
			if err != nil && !errors.Is(err, os.ErrExist) {
				err = os.Rename(name, path) // a file system without hard links
			}
			os.Remove(name)
			if errors.Is(err, os.ErrExist) {
				err = nil
			}
		}
		if err != nil {
			os.Remove(name)
		}
	}
	return "", errors.New("Invalid persistent notification token")
}
