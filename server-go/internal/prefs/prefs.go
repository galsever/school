// Package prefs keeps own display names and hidden flags for teams and channels (DATA_DIR/prefs.json).
// Keys are team ids (GUID) and channel ids (19:...@thread.tacv2); the two never collide.
package prefs

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// ID is a valid team or channel id.
var ID = regexp.MustCompile(`^[A-Za-z0-9:@._\-]{10,200}$`)

// Store is the prefs file, loaded once.
type Store struct {
	path string
	mu   sync.Mutex
	data *file
}

type file struct {
	Names  map[string]string `json:"names"`
	Hidden []string          `json:"hidden"`
}

func New(path string) *Store { return &Store{path: path} }

func (s *Store) load() *file {
	if s.data == nil {
		var d file
		if b, err := os.ReadFile(s.path); err == nil {
			_ = json.Unmarshal(b, &d)
		}
		if d.Names == nil {
			d.Names = map[string]string{}
		}
		if d.Hidden == nil {
			d.Hidden = []string{}
		}
		s.data = &d
	}
	return s.data
}

// AnySet reports whether any name or hidden flag is set.
func (s *Store) AnySet() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.load()
	return len(d.Names) > 0 || len(d.Hidden) > 0
}

// Name is the own name of item, else def.
func (s *Store) Name(item, def string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.load().Names[item]; n != "" {
		return n
	}
	return def
}

// Hidden reports whether item is hidden.
func (s *Store) Hidden(item string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.load().Hidden, item)
}

// Update applies {name?, hidden?}: an empty or null name puts Microsoft's back.
func (s *Store) Update(item string, changes map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.load()
	if v, ok := changes["name"]; ok {
		n, _ := v.(string)
		if v != nil && n == "" {
			if _, isStr := v.(string); !isStr {
				b, _ := json.Marshal(v)
				n = string(b)
				if v == false {
					n = ""
				}
			}
		}
		n = strings.TrimSpace(n)
		if r := []rune(n); len(r) > 80 {
			n = string(r[:80])
		}
		if n != "" {
			d.Names[item] = n
		} else {
			delete(d.Names, item)
		}
	}
	if v, ok := changes["hidden"]; ok {
		on := truthy(v)
		has := slices.Contains(d.Hidden, item)
		if on && !has {
			d.Hidden = append(d.Hidden, item)
		} else if !on && has {
			d.Hidden = slices.DeleteFunc(d.Hidden, func(x string) bool { return x == item })
		}
	}
	return s.save(d)
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		return x.String() != "0" && x.String() != "0.0"
	case float64:
		return x != 0
	}
	return true
}

// save writes like Python: json.dumps(d, ensure_ascii=False, indent=1), via a tmp file.
func (s *Store) save(d *file) error {
	var b strings.Builder
	b.WriteString("{\n \"names\": {")
	keys := make([]string, 0, len(d.Names))
	for k := range d.Names {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for i, k := range keys {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n  " + jstr(k) + ": " + jstr(d.Names[k]))
	}
	if len(keys) > 0 {
		b.WriteString("\n ")
	}
	b.WriteString("},\n \"hidden\": [")
	for i, h := range d.Hidden {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString("\n  " + jstr(h))
	}
	if len(d.Hidden) > 0 {
		b.WriteString("\n ")
	}
	b.WriteString("]\n}")
	tmp := strings.TrimSuffix(s.path, ".json") + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func jstr(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSuffix(b.String(), "\n")
}
