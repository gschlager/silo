// Package configupdate finds things in a project's .silo.yml (and
// .silo.local.yml) that are out of date with this silo version, and changes
// them when you agree. `silo config update` runs it; `silo up` mentions it
// when there's something to update.
package configupdate

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/gschlager/silo/internal/config"
	"gopkg.in/yaml.v3"
)

// Suggestion is one proposed change to a project file.
type Suggestion struct {
	// ID identifies the suggestion across runs (rule and file), so one you
	// declined isn't asked again in the same session.
	ID     string
	File   string // the project file it changes
	Title  string // one line
	Detail string // why, and what else it changes
	// Before and After are the project file's content, for showing a diff.
	Before, After string
	// Others are other files it changes (secrets.yml, the global config),
	// with their new content.
	Others []FileChange
	// Careful is set for changes that need a decision (they drop something,
	// or silo can't tell what's right), so the default answer is no.
	Careful bool
	// Mode is the permission for a new File; 0 means 0644.
	Mode os.FileMode
}

// FileChange is a file and its new content.
type FileChange struct {
	Path, Before, After string
	Mode                os.FileMode
}

// Apply writes the changes.
func (s Suggestion) Apply() error {
	for _, o := range s.Others {
		if err := writeAtomic(o.Path, o.After, o.Mode); err != nil {
			return err
		}
	}
	mode := s.Mode
	if mode == 0 {
		mode = 0644
	}
	return writeAtomic(s.File, s.After, mode)
}

// projectFiles are the files checked, the shared one first.
var projectFiles = [][]string{{".silo.yml", ".silo.yaml"}, {".silo.local.yml", ".silo.local.yaml"}}

// Check returns the suggestions for the project in dir. It reads files and
// changes nothing. projectKey is the project's name in secrets.yml (see
// config.AssignContainerName); it's only needed for moving credentials.
func Check(dir, projectKey string) ([]Suggestion, error) {
	global, err := config.LoadGlobalConfig()
	if err != nil {
		return nil, err
	}
	var out []Suggestion
	for _, names := range projectFiles {
		for _, name := range names {
			path := filepath.Join(dir, name)
			data, err := os.ReadFile(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			c := &checker{dir: dir, path: path, name: name, src: string(data), global: global, projectKey: projectKey}
			d, err := parseDoc(c.src)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			if d.root == nil {
				break
			}
			c.doc = d
			for _, rule := range []func(*checker) ([]Suggestion, error){
				(*checker).secretsKey,
				(*checker).image,
				(*checker).mounts,
				(*checker).credentials,
				(*checker).httpPorts,
				(*checker).unknownKeys,
			} {
				s, err := rule(c)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", path, err)
				}
				out = append(out, s...)
			}
			break
		}
	}
	return out, nil
}

// ApplyAll applies the suggestions for the project in dir, except the careful
// ones, checking again after each change. It returns how many it applied and
// the suggestions it left alone.
func ApplyAll(dir, projectKey string) (applied int, left []Suggestion, err error) {
	done := map[string]bool{}
	for {
		all, err := Check(dir, projectKey)
		if err != nil {
			return applied, nil, err
		}
		left = nil
		var next *Suggestion
		for _, s := range all {
			switch {
			case s.Careful || done[s.ID]:
				left = append(left, s)
			case next == nil:
				next = &s
			}
		}
		if next == nil {
			return applied, left, nil
		}
		if err := next.Apply(); err != nil {
			return applied, nil, fmt.Errorf("%s: %w", next.Title, err)
		}
		done[next.ID] = true
		applied++
	}
}

type checker struct {
	dir, path, name, src string
	doc                  *doc
	global               *config.GlobalConfig
	projectKey           string
}

// edit returns the file content after fn changed a fresh copy of it.
func (c *checker) edit(fn func(*doc) error) (string, error) {
	d, err := parseDoc(c.src)
	if err != nil {
		return "", err
	}
	if err := fn(d); err != nil {
		return "", err
	}
	return d.text(), nil
}

func (c *checker) suggestion(id, title, detail string, fn func(*doc) error) (Suggestion, error) {
	after, err := c.edit(fn)
	if err != nil {
		return Suggestion{}, err
	}
	return Suggestion{ID: id + ":" + c.path, File: c.path, Title: title, Detail: detail, Before: c.src, After: after}, nil
}

// image: an older release of the default image's distribution.
func (c *checker) image() ([]Suggestion, error) {
	e, ok := c.doc.get("image")
	if !ok || e.val.Kind != yaml.ScalarNode {
		return nil, nil
	}
	cur, def := e.val.Value, c.global.DefaultImage
	curDistro, curRel := splitImage(cur)
	defDistro, defRel := splitImage(def)
	if curDistro == "" || curDistro != defDistro || !olderRelease(curRel, defRel) {
		return nil, nil
	}
	// Keep a remote prefix like "images:".
	updated := strings.TrimSuffix(cur, curRel) + defRel
	s, err := c.suggestion("image",
		fmt.Sprintf("Use %s instead of %s", updated, cur),
		fmt.Sprintf("%s is the default now. The container keeps its image until you recreate it (silo rm && silo up).", def),
		func(d *doc) error {
			e, _ := d.get("image")
			return d.replaceToken(e.val, updated)
		})
	return []Suggestion{s}, err
}

// splitImage splits "fedora/44" or "images:fedora/44" into distribution and
// release.
func splitImage(image string) (string, string) {
	if i := strings.IndexByte(image, ':'); i >= 0 {
		image = image[i+1:]
	}
	distro, rel, ok := strings.Cut(image, "/")
	if !ok {
		return "", ""
	}
	return distro, rel
}

// olderRelease compares numeric releases like "44" or "24.04"; anything
// else (rawhide, edge) is never older.
func olderRelease(a, b string) bool {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(pa), len(pb)); i++ {
		var x, y int
		var err error
		if i < len(pa) {
			if x, err = strconv.Atoi(pa[i]); err != nil {
				return false
			}
		}
		if i < len(pb) {
			if y, err = strconv.Atoi(pb[i]); err != nil {
				return false
			}
		}
		if x != y {
			return x < y
		}
	}
	return false
}

// mounts: project files can't declare host mounts anymore; they go to the
// global config's project_mounts.
func (c *checker) mounts() ([]Suggestion, error) {
	e, ok := c.doc.get("mounts")
	if !ok {
		return nil, nil
	}
	var mounts []string
	if e.val.Kind == yaml.SequenceNode {
		for _, n := range e.val.Content {
			if n.Kind == yaml.ScalarNode {
				mounts = append(mounts, n.Value)
			}
		}
	}
	key := config.PathScopedProjectName(c.dir)
	s, err := c.suggestion("mounts",
		"Move mounts: to the global config",
		"Project files are writable from inside the container, so silo only takes host mounts from "+
			config.GlobalConfigPath()+" now, and refuses to start with mounts: in "+c.name+".",
		func(d *doc) error { return d.remove("mounts") })
	if err != nil {
		return nil, err
	}
	if len(mounts) > 0 {
		gpath := config.GlobalConfigPath()
		before, err := readOptional(gpath)
		if err != nil {
			return nil, err
		}
		after, err := withProjectMounts(before, key, mounts)
		if err != nil {
			return nil, err
		}
		s.Others = append(s.Others, FileChange{Path: gpath, Before: before, After: after, Mode: 0644})
	}
	return []Suggestion{s}, nil
}

// credentials: git.credential and tools.<name>.credential belong in
// secrets.yml, which isn't in the repo and which the agent can't edit.
func (c *checker) credentials() ([]Suggestion, error) {
	type cred struct {
		path    []string
		secret  string
		meaning string
	}
	var creds []cred
	if _, ok := c.doc.get("git", "credential"); ok {
		creds = append(creds, cred{[]string{"git", "credential"}, "github", "the reserved github key: GITHUB_TOKEN for git, and GH_TOKEN for gh too"})
	}
	if tools, ok := c.doc.get("tools"); ok {
		for _, t := range entries(tools.val) {
			if _, ok := c.doc.get("tools", t.key.Value, "credential"); !ok {
				continue
			}
			env := strings.ToUpper(t.key.Value) + "_TOKEN"
			creds = append(creds, cred{[]string{"tools", t.key.Value, "credential"}, env, "the same variable, " + env})
		}
	}

	var out []Suggestion
	for _, cr := range creds {
		e, _ := c.doc.get(cr.path...)
		fields := map[string]string{}
		for _, f := range entries(e.val) {
			fields[f.key.Value] = f.val.Value
		}
		where := strings.Join(cr.path, ".")
		var value, extra string
		switch {
		case fields["source"] == "1password" && fields["ref"] != "":
			value = fields["ref"]
		case fields["source"] == "token" && fields["value"] != "":
			value = fields["value"]
			extra = " The token is in this file as plain text, so it's probably in the repo's history too: rotate it."
		}
		if value == "" || c.projectKey == "" {
			// secrets.yml takes a value or an op:// reference; this one
			// (e.g. an env: source) has to be moved by hand.
			s, err := c.suggestion("credential-"+where, "Remove "+where,
				fmt.Sprintf("silo doesn't read credentials from project files anymore and refuses to start with one. Put the token in %s as %s yourself, then remove this.",
					config.SecretsPath(), cr.secret),
				func(d *doc) error { return d.remove(cr.path...) })
			if err != nil {
				return nil, err
			}
			s.Careful = true
			out = append(out, s)
			continue
		}
		s, err := c.suggestion("credential-"+where,
			"Move "+where+" to secrets.yml",
			fmt.Sprintf("secrets.yml isn't part of the repo and can't be changed from inside the container. It becomes %s in the %s entry, as %s.%s",
				cr.secret, c.projectKey, cr.meaning, extra),
			func(d *doc) error { return d.remove(cr.path...) })
		if err != nil {
			return nil, err
		}
		spath := config.SecretsPath()
		before, err := readOptional(spath)
		if err != nil {
			return nil, err
		}
		after, err := withSecret(before, c.projectKey, cr.secret, value)
		if err != nil {
			return nil, err
		}
		s.Others = append(s.Others, FileChange{Path: spath, Before: before, After: after, Mode: 0600})
		out = append(out, s)
	}
	return out, nil
}

// secretsKey: a short-lived silo version named the project's entry in
// secrets.yml <project>-<hash>. silo only reads the readable name now.
func (c *checker) secretsKey() ([]Suggestion, error) {
	if strings.HasPrefix(c.name, ".silo.local") {
		return nil, nil // once per project, with the shared file
	}
	old, cur := config.PathScopedProjectName(c.dir), c.projectKey
	if cur == "" || old == cur {
		return nil, nil
	}
	path := config.SecretsPath()
	src, err := readOptional(path)
	if err != nil || strings.TrimSpace(src) == "" {
		return nil, err
	}
	d, err := parseDoc(src)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	oe, ok := d.get(old)
	if !ok {
		return nil, nil
	}
	empty := func(n *yaml.Node) bool {
		return (n.Kind == yaml.ScalarNode && n.Tag == "!!null") || (n.Kind == yaml.MappingNode && len(n.Content) == 0)
	}
	ce, hasCur := d.get(cur)
	s := Suggestion{ID: "secrets-key:" + path, File: path, Mode: 0600, Before: src}
	switch {
	case empty(oe.val):
		s.Title = "Remove the empty " + old + " entry from secrets.yml"
		s.Detail = "silo named the project's secrets entry " + old + " for a short while. It reads " + cur + " now."
		err = d.remove(old)
	case !hasCur || empty(ce.val):
		s.Title = "Rename " + old + " to " + cur + " in secrets.yml"
		s.Detail = "silo named the project's secrets entry " + old + " for a short while. It only reads " + cur + " now, so these secrets aren't used until the entry is renamed."
		if err = d.replaceToken(oe.key, cur); err == nil && hasCur {
			err = d.remove(cur) // the stub silo up added
		}
	default:
		s.Title = "Remove the old " + old + " entry from secrets.yml"
		s.Detail = "silo only reads " + cur + ", which has secrets too. Copy anything you still need from " + old + " to " + cur + " first."
		s.Careful = true
		err = d.remove(old)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	s.After = d.text()
	return []Suggestion{s}, nil
}

// webPorts are container ports that dev web servers usually listen on: Rails,
// Ember, Vite, Django, webpack, Rack, Storybook, MailHog, MailCatcher, ...
var webPorts = []int{1080, 3000, 3001, 4000, 4200, 4321, 4567, 5000, 5173, 6006, 8000, 8025, 8080, 8888, 9292}

// httpPorts: port forwards on a usual web server port without http: true.
// With it, the silo service serves them at <project>.localhost.
func (c *checker) httpPorts() ([]Suggestion, error) {
	type item struct {
		index int // in its list
		port  int
		where string // "ports" or "daemons.rails.ports"
	}
	var items []item
	forwarded := map[int]bool{}
	collect := func(seq *yaml.Node, where string, top bool) {
		if seq == nil || seq.Kind != yaml.SequenceNode {
			return
		}
		for i, n := range seq.Content {
			spec, http := portItem(n)
			cp, ok := config.PortForward{Spec: spec}.ContainerPort()
			if !ok {
				continue
			}
			if top {
				forwarded[cp] = true
			} else if forwarded[cp] {
				continue // the top-level entry is the one to mark
			}
			if !http && slices.Contains(webPorts, cp) {
				items = append(items, item{i, cp, where})
			}
		}
	}
	if e, ok := c.doc.get("ports"); ok {
		collect(e.val, "ports", true)
	}
	if e, ok := c.doc.get("daemons"); ok {
		for _, dm := range entries(e.val) {
			if p, ok := c.doc.get("daemons", dm.key.Value, "ports"); ok {
				collect(p.val, "daemons."+dm.key.Value+".ports", false)
			}
		}
	}

	var out []Suggestion
	for _, it := range items {
		label := strconv.Itoa(it.port)
		if strings.HasPrefix(it.where, "daemons.") {
			label += " (" + strings.Split(it.where, ".")[1] + ")"
		}
		s, err := c.suggestion("http-"+it.where+"-"+strconv.Itoa(it.port),
			"Mark port "+label+" as http: true",
			"It looks like a web server. With http: true the silo service serves it at a <project>.localhost name, with HTTPS, and the web UI links to it. "+
				"The first http: port of a project gets <project>.localhost itself. "+
				"An http: port without a host port (just 3000, not 3000:13000) isn't forwarded to localhost anymore, so it can't clash with other projects.",
			func(d *doc) error { return d.markHTTP(it.where, it.index) })
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// portItem returns a port list item's spec and whether it has http: true.
func portItem(n *yaml.Node) (string, bool) {
	switch n.Kind {
	case yaml.ScalarNode:
		return n.Value, false
	case yaml.MappingNode:
		var spec string
		var http bool
		for _, f := range entries(n) {
			switch f.key.Value {
			case "port":
				spec = f.val.Value
			case "http":
				http = f.val.Value == "true"
			}
		}
		return spec, http
	}
	return "", false
}

// markHTTP adds http: true to the index-th item of the port list at where
// ("ports" or "daemons.<name>.ports").
func (d *doc) markHTTP(where string, index int) error {
	e, ok := d.get(strings.Split(where, ".")...)
	if !ok || e.val.Kind != yaml.SequenceNode || index >= len(e.val.Content) {
		return fmt.Errorf("%s: port %d not found", where, index)
	}
	n := e.val.Content[index]
	flow := e.val.Style&yaml.FlowStyle != 0
	switch n.Kind {
	case yaml.ScalarNode:
		text, err := d.tokenText(n)
		if err != nil {
			return err
		}
		if flow {
			return d.replaceToken(n, "{port: "+text+", http: true}")
		}
		// "- 3000" becomes "- port: 3000" with "http: true" below it.
		if err := d.replaceToken(n, "port: "+text); err != nil {
			return err
		}
		d.insertLine(n.Line, strings.Repeat(" ", n.Column-1)+"http: true")
		return nil
	case yaml.MappingNode:
		last := n.Content[len(n.Content)-1]
		if n.Style&yaml.FlowStyle != 0 || flow {
			// {name: web, port: 9292} gets ", http: true" after the last value.
			line := d.lines[last.Line-1]
			end, err := tokenEnd(line, last.Column-1, last)
			if err != nil {
				return err
			}
			d.lines[last.Line-1] = line[:end] + ", http: true" + line[end:]
			return nil
		}
		if last.Kind != yaml.ScalarNode {
			return fmt.Errorf("line %d: can't add http: here", n.Line)
		}
		d.insertLine(last.Line, strings.Repeat(" ", n.Content[0].Column-1)+"http: true")
		return nil
	}
	return fmt.Errorf("line %d: not a port", n.Line)
}

// unknownKeys: top-level keys silo doesn't know (anymore). It ignores them,
// which hides typos and leftovers.
func (c *checker) unknownKeys() ([]Suggestion, error) {
	known := projectKeys()
	var out []Suggestion
	for _, e := range entries(c.doc.root) {
		key := e.key.Value
		if slices.Contains(known, key) {
			continue
		}
		var s Suggestion
		var err error
		switch {
		case key == "docker" && e.val.Value == "true":
			if _, has := c.doc.get("nesting"); has {
				s, err = c.suggestion("unknown-docker", "Remove docker: true",
					"docker: was replaced by nesting:, which this file already sets.",
					func(d *doc) error { return d.remove("docker") })
			} else {
				s, err = c.suggestion("unknown-docker", "Replace docker: true with nesting: true",
					"docker: was replaced by nesting: true, which lets you run Docker or Podman in the container. silo ignores docker:.",
					func(d *doc) error {
						e, _ := d.get("docker")
						return d.replaceToken(e.key, "nesting")
					})
			}
		case key == "docker" || key == "compose":
			s, err = c.suggestion("unknown-"+key, "Remove "+key+":",
				"silo dropped its Docker Compose support and ignores "+key+":. With nesting: true you can run docker compose yourself, e.g. as a daemon.",
				func(d *doc) error { return d.remove(key) })
		default:
			if near := closest(key, known); near != "" {
				if _, has := c.doc.get(near); !has {
					s, err = c.suggestion("unknown-"+key, fmt.Sprintf("Rename %s: to %s:", key, near),
						fmt.Sprintf("silo doesn't know %s: and ignores it. Did you mean %s:?", key, near),
						func(d *doc) error {
							e, _ := d.get(key)
							return d.replaceToken(e.key, near)
						})
					break
				}
			}
			s, err = c.suggestion("unknown-"+key, "Remove "+key+":",
				"silo doesn't know "+key+": and ignores it. Remove it only if it isn't meant for something else.",
				func(d *doc) error { return d.remove(key) })
			s.Careful = true
		}
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// projectKeys are the top-level keys of .silo.yml.
func projectKeys() []string {
	var keys []string
	t := reflect.TypeOf(config.ProjectConfig{})
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("yaml"), ",")
		if name != "" && name != "-" {
			keys = append(keys, name)
		}
	}
	return keys
}

// closest returns the known key within two edits of key, if there is one.
func closest(key string, known []string) string {
	best, bestDist := "", 3
	for _, k := range known {
		if d := editDistance(key, k); d < bestDist {
			best, bestDist = k, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}
