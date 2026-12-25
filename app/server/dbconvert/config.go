package dbconvert

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/BurntSushi/toml"
)

// setTopLevelString changes one top-level string in a TOML file and leaves
// every other byte alone, including comments. A missing file is left missing.
func setTopLevelString(path, key, value string) error {
	path, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	current := map[string]any{}
	if err := toml.Unmarshal(body, &current); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	if current[key] == value {
		return nil
	}
	assignment := fmt.Sprintf("%s = %q", key, value)
	if _, set := current[key]; set {
		line := regexp.MustCompile(`(?m)^[ \t]*` + regexp.QuoteMeta(key) + `[ \t]*=[ \t]*("[^"\n]*"|'[^'\n]*')`)
		at := line.FindIndex(body)
		if at == nil {
			return fmt.Errorf("cannot find the %s setting in %s", key, path)
		}
		body = bytes.Join([][]byte{body[:at[0]], []byte(assignment), body[at[1]:]}, nil)
	} else {
		body = append([]byte(assignment+"\n"), body...)
	}
	changed := map[string]any{}
	if err := toml.Unmarshal(body, &changed); err != nil || changed[key] != value {
		return fmt.Errorf("could not set %s in %s: %w", key, path, errors.Join(err, errors.New("set it by hand")))
	}
	return writeFileAtomic(path, body, info.Mode().Perm())
}
