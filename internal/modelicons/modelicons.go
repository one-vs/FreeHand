// Package modelicons finds the brand icon of a model name (Claude's spark before
// claude-opus-5-5, OpenAI's mark before gpt-6.1) from a bundled index, without a
// table of models kept in code. Nothing is fetched at run time.
//
// The index (model-icons.json) maps model -> maker, family -> maker and
// model -> family, built from the models.dev catalog, and carries the LobeHub
// icons some name leads to. A name neither source knows gets no icon.
package modelicons

import (
	_ "embed"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
	"sync"
)

//go:embed model-icons.json
var bundled []byte

var (
	slugRE  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,60}$`)
	datedRE = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2}|\d{4}|latest|preview|free|thinking|exp)$`)
	wordRE  = regexp.MustCompile(`[^a-z0-9]+`)
	three   = regexp.MustCompile(`[a-z]{3}`)
	two     = regexp.MustCompile(`[a-z]{2}`)
	digits  = regexp.MustCompile(`\d+$`)
)

// Index is the lookup data of the bundled file.
type Index struct {
	Version  string            `json:"version"`
	Icons    []string          `json:"icons"`
	Models   map[string]string `json:"models"`
	Families map[string]string `json:"families"`
	FamilyOf map[string]string `json:"family_of"`
	Heads    []string          `json:"heads"`
	SVG      map[string]string `json:"svg"`

	iconSet map[string]bool
	sorted  []string
	heads   map[string]bool
}

var (
	once  sync.Once
	index *Index
)

// Bundled returns the index shipped with the program, read once.
func Bundled() *Index {
	once.Do(func() {
		index = &Index{}
		_ = json.Unmarshal(bundled, index)
		index.prepare()
	})
	return index
}

func (x *Index) prepare() {
	x.iconSet = map[string]bool{}
	for _, i := range x.Icons {
		x.iconSet[i] = true
	}
	x.sorted = append([]string(nil), x.Icons...)
	sort.Strings(x.sorted)
	x.heads = map[string]bool{}
	for _, h := range x.Heads {
		x.heads[h] = true
	}
}

// Norm makes "Claude-Opus-4.5" and "claude_opus_4_5" one name: lower case, words joined by "-".
func Norm(name string) string {
	var words []string
	for _, w := range wordRE.Split(strings.ToLower(name), -1) {
		if w != "" {
			words = append(words, w)
		}
	}
	return strings.Join(words, "-")
}

// Base is a model's own name, without the date, a "latest" or the ":free" a service adds.
func Base(name string) string {
	parts := strings.Split(name, "/")
	last := strings.SplitN(parts[len(parts)-1], ":", 2)[0]
	n := Norm(strings.TrimLeft(last, "~"))
	for datedRE.MatchString(n) {
		n = datedRE.ReplaceAllString(n, "")
	}
	return n
}

// brand is the icon of a family or maker word: "qwen3" is qwen, "x-ai" xai,
// "mistralai" mistral; loose, for a maker, also an icon named after it.
func (x *Index) brand(word string, loose bool) string {
	word = Norm(word)
	tries := []string{word, digits.ReplaceAllString(word, ""), strings.ReplaceAll(word, "-", ""),
		strings.Split(word, "-")[0]}
	for _, t := range tries[:4] {
		if strings.HasSuffix(t, "ai") && len(t) > 4 {
			tries = append(tries, t[:len(t)-2])
		}
	}
	seen := map[string]bool{}
	for _, t := range tries {
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		if x.iconSet[t+"-color"] {
			return t + "-color"
		}
		if x.iconSet[t] {
			return t
		}
	}
	if loose && len(word) >= 4 {
		p := strings.ReplaceAll(word, "-", "")
		first := ""
		for _, i := range x.sorted {
			if strings.HasPrefix(i, p) {
				if strings.HasSuffix(i, "-color") {
					return i
				}
				if first == "" {
					first = i
				}
			}
		}
		return first
	}
	return ""
}

// IconFor is the icon's name for a model's name, or "" when neither source knows it.
// The longest end of the name the catalog knows (or a family it knows, for a model
// newer than the catalog) is the model; what comes before it are a gateway's words.
func (x *Index) IconFor(model string) string {
	if len(x.iconSet) == 0 || model == "" {
		return ""
	}
	parts := strings.Split(model, "/")
	var hints []string
	for _, p := range parts[:len(parts)-1] {
		hints = append(hints, Norm(p))
	}
	words := strings.Split(Base(model), "-")
	if len(words) == 1 && words[0] == "" {
		words = nil
	}
	foundAt, maker, family := -1, "", ""
	for i := range words {
		name := strings.Join(words[i:], "-")
		if m, ok := x.Models[name]; ok {
			foundAt, maker, family = i, m, x.FamilyOf[name]
			break
		}
		fam := ""
		for j := min(len(words), i+3); j > i; j-- {
			if c := strings.Join(words[i:j], "-"); x.hasFamily(c) {
				fam = c
				break
			}
		}
		if fam != "" {
			foundAt, maker, family = i, x.Families[fam], fam
			break
		}
	}
	var named []string
	for _, w := range words {
		if x.heads[digits.ReplaceAllString(w, "")] {
			named = append(named, w)
		}
	}
	if foundAt < 0 {
		for _, w := range append(append([]string(nil), named...), words...) {
			if three.MatchString(w) {
				if got := x.brand(w, false); got != "" {
					return got
				}
			}
		}
		for _, h := range hints {
			if got := x.brand(h, false); got != "" {
				return got
			}
		}
		return ""
	}
	type try struct {
		word  string
		loose bool
	}
	tries := []try{{words[foundAt], false}}
	for _, w := range named {
		tries = append(tries, try{w, false})
	}
	tries = append(tries, try{strings.Split(family, "-")[0], false}, try{x.Families[family], true}, try{maker, true})
	for _, h := range hints {
		tries = append(tries, try{h, true})
	}
	for _, t := range tries {
		if t.word != "" && two.MatchString(t.word) {
			if got := x.brand(t.word, t.loose); got != "" {
				return got
			}
		}
	}
	return ""
}

func (x *Index) hasFamily(name string) bool {
	_, ok := x.Families[name]
	return ok
}

// IconsFor maps each name to its icon ("" for none).
func IconsFor(names []string) map[string]string {
	x := Bundled()
	out := make(map[string]string, len(names))
	for _, n := range names {
		out[n] = x.IconFor(n)
	}
	return out
}

// SVG is the bundled SVG of an icon, or nil when there is none.
func SVG(slug string) []byte {
	if !slugRE.MatchString(slug) {
		return nil
	}
	body, ok := Bundled().SVG[slug]
	if !ok {
		return nil
	}
	return []byte(body)
}
