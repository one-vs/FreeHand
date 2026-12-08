package desktop

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
)

// recoveryMax bounds the write-ahead copy of the page's unsaved changes.
const recoveryMax = 96_000_000

// Recovery is a last-mile write-ahead copy of changes the page makes while the
// local service cannot take them (draft-recovery.json): they are replayed to
// /api/workbench/state when it is back, and dropped once acknowledged.
type Recovery struct{ Path string }

func recoveryKey(k string) bool {
	return strings.HasPrefix(k, "freehand.") || k == "folded" || k == "next" || k == "noside"
}

// Read is the kept changes; none when there is no valid file.
func (r Recovery) Read() map[string]any {
	out := map[string]any{}
	raw, err := os.ReadFile(r.Path)
	if err != nil || json.Unmarshal(raw, &out) != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func (r Recovery) write(data map[string]any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if len(raw) > recoveryMax {
		return errors.New("draft recovery storage exceeds 96 MB")
	}
	if err := os.MkdirAll(filepath.Dir(r.Path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(r.Path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(r.Path+".tmp", r.Path)
}

// Save merges changes into the kept copy; object values merge one level deep.
func (r Recovery) Save(changes map[string]any) error {
	data := r.Read()
	for k, v := range changes {
		if !recoveryKey(k) || len(k) > 200 {
			return errors.New("invalid UI preference key")
		}
		if obj, ok := v.(map[string]any); ok {
			merged, _ := data[k].(map[string]any)
			if merged == nil {
				merged = map[string]any{}
			}
			for part, entry := range obj {
				merged[part] = entry
			}
			data[k] = merged
		} else {
			data[k] = v
		}
	}
	return r.write(data)
}

// Ack drops what the service has taken, unless it has changed since.
func (r Recovery) Ack(changes map[string]any) error {
	data := r.Read()
	for k, v := range changes {
		obj, isObj := v.(map[string]any)
		kept, keptObj := data[k].(map[string]any)
		switch {
		case isObj && keptObj:
			for part, entry := range obj {
				if reflect.DeepEqual(kept[part], entry) {
					delete(kept, part)
				}
			}
			if len(kept) == 0 {
				delete(data, k)
			}
		case reflect.DeepEqual(data[k], v):
			delete(data, k)
		}
	}
	return r.write(data)
}
