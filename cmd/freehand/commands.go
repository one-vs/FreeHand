package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/one-vs/freehand-go/internal/auth"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/proc"
	"github.com/one-vs/freehand-go/internal/session"
	"github.com/tidwall/gjson"
)

var googleServices = map[string]bool{"vertex": true, "vertex-claude": true}

// keyEnvNames is every variable a key service's key is saved under.
func keyEnvNames() []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range config.Services {
		if s.APIKeyEnv != "" && !seen[s.APIKeyEnv] {
			seen[s.APIKeyEnv] = true
			out = append(out, s.APIKeyEnv)
		}
	}
	return out
}

// readLine is a line typed at a terminal, or offered when nothing is typed or
// nobody is there to type it.
func (a *app) readLine(prompt, offered string) string {
	if !a.terminal() {
		return offered
	}
	if offered != "" {
		fmt.Fprintf(a.stdout, "%s [%s]: ", prompt, offered)
	} else {
		fmt.Fprintf(a.stdout, "%s: ", prompt)
	}
	line, _ := a.in.readLine()
	if s := strings.TrimSpace(line); s != "" {
		return s
	}
	return offered
}

// readSecret is a key typed without echo, or the first line of a pipe; never an
// argument, which the shell would record.
func (a *app) readSecret(prompt string) (string, error) {
	if a.terminal() {
		fmt.Fprint(a.stdout, prompt)
		s, err := readHidden(a.stdinFile)
		fmt.Fprintln(a.stdout)
		return strings.TrimSpace(s), err
	}
	line, err := a.in.readLine()
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// askPlaces is the places the service's address leaves open, from the flags or
// typed at a terminal; nil (said why) when one is missing or malformed.
func (a *app) askPlaces(args *args, id, label string) map[string]string {
	places := map[string]string{}
	if args.str("key_env") != "" {
		return places
	}
	for _, pv := range config.ServicePlaces(id) {
		v := args.str(pv.Name)
		if v == "" {
			v = a.readLine(label+" "+pv.Name, pv.Value)
		}
		v = strings.TrimSpace(v)
		places[pv.Name] = v
		if p := config.PlaceProblem(pv.Name, v); p != "" {
			if v == "" {
				p += " Pass --" + pv.Name + "."
			}
			a.errorf("%s", p)
			return nil
		}
	}
	return places
}

func (a *app) cmdLogin(args *args) int {
	svc := args.str("service")
	if svc == "copilot" && args.str("key_env") == "" {
		a.errorf("GitHub Copilot is not supported in this build of Freehand.")
		return 1
	}
	if googleServices[svc] && args.str("key_env") == "" {
		return a.loginGoogle(args, svc)
	}
	if args.str("key_env") != "" || svc != "chatgpt" {
		return a.loginKey(args, svc)
	}
	store := auth.NewStore()
	hint := remoteSignIn(args.int("port"))
	if hint != "" {
		a.errorf("%s", hint)
	}
	acct, first, err := store.Login(context.Background(), auth.LoginOptions{NewAccount: args.flag("new_account"),
		Port: args.int("port"), NoBrowser: args.flag("no_browser") || hint != "",
		Notify: func(msg string) { fmt.Fprintln(a.stdout, msg) }})
	if err != nil {
		a.errorf("Sign-in failed: %v", err)
		return 1
	}
	who := acct.Email
	if who == "" {
		who = acct.Subject
	}
	a.printf("Signed in with ChatGPT as %s.", who)
	if !acct.PlanUsage {
		a.printf("Plan usage was not granted, so Freehand cannot use your ChatGPT plan with this sign-in. Run " +
			"`freehand login` again and allow it, or use your own API key (`freehand login openai`).")
		return 1
	}
	if first {
		a.printf("\nYou're using your ChatGPT plan\nFreehand's requests count toward your ChatGPT plan usage. You can " +
			"cap Freehand's weekly share or check your usage at " + auth.UsageURL + "\n")
	}
	a.printf("Using ChatGPT plan · Manage usage: %s", auth.UsageURL)
	if args.flag("default") {
		if _, err := config.SetDefaultProvider(config.ProviderResponses, config.NewDoc()); err != nil {
			a.errorf("%v", err)
			return 1
		}
	}
	return 0
}

func remoteSignIn(port int) string {
	if port == 0 {
		port = auth.DefaultPort
	}
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
		return fmt.Sprintf("This is a remote machine: the sign-in ends at 127.0.0.1:%d here. Forward that port from "+
			"your own computer first (ssh -L %d:127.0.0.1:%d <this host>), then open the link there.", port, port, port)
	}
	for _, f := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(f); err == nil {
			return fmt.Sprintf("This is a container: the sign-in ends at 127.0.0.1:%d inside it, which your browser "+
				"cannot reach. Sign in on your own machine instead, or publish the port.", port)
		}
	}
	return ""
}

func (a *app) loginGoogle(args *args, id string) int {
	svc, _ := config.ServiceByID(id)
	problem := auth.GoogleProblem()
	places := a.askPlaces(args, id, svc.Label)
	if places == nil {
		return 1
	}
	extra, err := config.ServiceSettings(id, places, "")
	if err != nil {
		a.errorf("%v", err)
		return 1
	}
	dropped, err := config.SetDefaultProvider(svc.Provider, extra)
	if err != nil {
		a.errorf("%v", err)
		return 1
	}
	msg := fmt.Sprintf("New sessions use %s in the project %s", svc.Label, places["project"])
	if len(dropped) > 0 {
		msg += fmt.Sprintf(" (removed the previous provider's %s from %s).", strings.Join(dropped, ", "), config.SettingsPath())
	} else {
		msg += "."
	}
	a.printf("%s", msg)
	if problem != "" {
		a.errorf("%s", problem)
	}
	return 0
}

func (a *app) loginKey(args *args, id string) int {
	label, provider, name := args.str("key_env"), "", args.str("key_env")
	var svc config.Service
	if name == "" {
		var ok bool
		if svc, ok = config.ServiceByID(id); !ok {
			a.errorf("Unknown service %s.", id)
			return 2
		}
		label, provider, name = svc.Label, svc.Provider, svc.APIKeyEnv
	}
	places := a.askPlaces(args, id, label)
	if places == nil {
		return 1
	}
	model := ""
	if svc.Deployment {
		model = args.str("deployment")
		if model == "" {
			model = a.readLine(label+" deployment name", svc.Model)
		}
		model = strings.TrimSpace(model)
	}
	key, err := a.readSecret(label + " API key (not shown): ")
	if err != nil && key == "" {
		return 1
	}
	if key == "" {
		a.errorf("No key given; nothing was saved.")
		return 1
	}
	store := auth.NewStore()
	others := store.HasLogin()
	for _, n := range keyEnvNames() {
		if auth.APIKey(n) != "" {
			others = true
		}
	}
	if _, err := store.SetAPIKey(name, key); err != nil {
		a.errorf("%v", err)
		return 1
	}
	a.printf("Saved in %s (only your account can read it). It is used when %s is not set in the environment.",
		store.Path(), name)
	if provider == "" {
		a.printf("Name it in the settings that use it: \"api_key_env\": \"%s\".", name)
		return 0
	}
	extra, err := config.ServiceSettings(id, places, model)
	if err != nil {
		a.errorf("%v", err)
		return 1
	}
	settings := config.LoadSettings()
	current := orStr(settings.Get("provider").String(), config.ProviderResponses)
	same := current == provider
	for _, k := range extra.Keys() {
		if k != "model" && settings.Get(k).Raw != extra.Get(k).Raw {
			same = false
		}
	}
	if args.flag("default") || (!same && !others) {
		dropped, err := config.SetDefaultProvider(provider, extra)
		if err != nil {
			a.errorf("%v", err)
			return 1
		}
		msg := "New sessions use " + label
		if len(dropped) > 0 {
			msg += fmt.Sprintf(" (removed the previous provider's %s from %s).", strings.Join(dropped, ", "), config.SettingsPath())
		} else {
			msg += "."
		}
		a.printf("%s", msg)
		return 0
	}
	if !same {
		flags := "--provider " + provider
		if b := extra.Get("api_base").String(); b != "" {
			flags += " --api-base " + b + " --api-key-env " + name
		}
		if svc.Deployment {
			flags += " --model " + extra.Get("model").String()
		}
		a.printf("Use it with `freehand %s`, or make it the default: `freehand login %s --default`.", flags, id)
	}
	return 0
}

func orStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func (a *app) cmdLogout(args *args) int {
	svc := args.str("service")
	if svc == "copilot" && args.str("key_env") == "" {
		a.errorf("GitHub Copilot is not supported in this build of Freehand.")
		return 1
	}
	store := auth.NewStore()
	if name := args.str("key_env"); name != "" || svc != "chatgpt" {
		label := name
		if name == "" {
			s, _ := config.ServiceByID(svc)
			label, name = s.Label, s.APIKeyEnv
		}
		removed, err := store.RemoveAPIKey(name)
		if err != nil {
			a.errorf("%v", err)
			return 1
		}
		if removed {
			a.printf("Removed the saved %s API key.", label)
		} else {
			a.printf("No %s API key is saved.", label)
		}
		return 0
	}
	acct, _ := store.Active()
	if acct == nil || acct.RefreshToken == "" {
		a.printf("Not signed in.")
		return 0
	}
	ok, err := store.Logout(context.Background())
	if err == nil && ok {
		a.printf("Signed out; the refresh token was revoked.")
	} else {
		a.printf("Signed out locally, but revocation could not be confirmed. To be sure, disconnect Freehand in ChatGPT " +
			"Settings > Security and login > Sign in with ChatGPT.")
	}
	return 0
}

func (a *app) cmdStatus(*args) int {
	store := auth.NewStore()
	acct, _ := store.Active()
	signedIn := acct != nil && acct.RefreshToken != ""
	if signedIn {
		a.printf("Signed in with ChatGPT as %s", orStr(acct.Email, acct.Subject))
		if acct.PlanUsage {
			a.printf("Using ChatGPT plan · Manage usage: %s", auth.UsageURL)
		} else {
			a.printf("Plan usage is not enabled for this sign-in; run `freehand login` again and allow it.")
		}
		left := acct.ExpiresAt - float64(time.Now().Unix())
		if left > 0 {
			a.printf("Access token: valid for %d min (refreshed automatically)", int(left/60))
		} else {
			a.printf("Access token: expired (refreshed automatically)")
		}
	} else {
		a.printf("Not signed in with ChatGPT (`freehand login`).")
	}
	saved := store.APIKeys()
	set := map[string]bool{}
	for _, n := range keyEnvNames() {
		set[n] = true
	}
	for n := range saved {
		set[n] = true
	}
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	found := 0
	for _, n := range names {
		switch {
		case os.Getenv(n) != "":
			a.printf("API key %s: environment", n)
			found++
		case saved[n] != "":
			a.printf("API key %s: saved", n)
			found++
		}
	}
	if found == 0 {
		a.printf("No API keys (`freehand login openai`, `freehand login anthropic`, or the environment).")
	}
	settings := config.LoadSettings()
	line := "Provider of new sessions: " + orStr(settings.Get("provider").String(), config.ProviderResponses)
	if _, ok := config.Gateway(settings); ok {
		line += " (through the gateway in config.json)"
	}
	a.printf("%s", line)
	a.printf("Credentials: %s", store.Path())
	if signedIn || found > 0 {
		return 0
	}
	return 1
}

func (a *app) cmdModels(args *args) int {
	ctx := context.Background()
	if args.flag("sync") {
		n, err := session.SyncCatalog(ctx, args.str("catalog_url"))
		if err != nil {
			a.errorf("Could not sync model catalog: %v", err)
			return 1
		}
		if n > 0 {
			a.printf("Synced %d model entries into %s.", n, home.ModelsPath())
		} else {
			a.printf("Catalog sync is disabled (`model_catalog_url` is empty/null) or returned no entries.")
		}
		return 0
	}
	settings := config.LoadSettings()
	var gw gjson.Result
	hasGW := false
	if args.str("provider") == "" {
		if g, ok := config.Gateway(settings); ok {
			gw, hasGW = gjson.ParseBytes(g.Bytes()), true
		}
	}
	name := args.str("provider")
	if name == "" {
		name = orStr(settings.Get("provider").String(), config.ProviderResponses)
	}
	if name == config.ProviderCopilot {
		a.errorf("GitHub Copilot is not supported in this build of Freehand.")
		return 1
	}
	prov := config.DefaultsOf(name)
	mine := orStr(settings.Get("provider").String(), config.ProviderResponses) == name
	base := prov.APIBase
	env := prov.APIKeyEnv
	if mine && settings.Get("api_base").String() != "" {
		base = settings.Get("api_base").String()
	}
	if mine && settings.Get("api_key_env").String() != "" {
		env = settings.Get("api_key_env").String()
	}
	if hasGW {
		base = orStr(gw.Get("api_base").String(), base)
		env = orStr(gw.Get("api_key_env").String(), env)
	}
	if base == "" {
		a.errorf("This provider has no address of its own: set \"api_base\" in config.json.")
		return 1
	}
	store := auth.NewStore()
	var models []auth.Model
	var err error
	if name == config.ProviderResponses && !hasGW && store.HasLogin() {
		var token string
		if token, err = store.AccessToken(ctx, false); err == nil {
			models, err = store.ListModels(ctx, token, base)
			c5, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, _ = session.RefreshModels(c5, token, base, name)
			cancel()
		}
	} else {
		key := auth.APIKey(env)
		if key == "" && strings.TrimRight(base, "/") == strings.TrimRight(prov.APIBase, "/") {
			d := config.NewDoc()
			_ = d.Set("provider", name)
			a.errorf("%s", orStr(session.CredentialsProblem(d), "Set "+env+"."))
			return 1
		}
		if name == config.ProviderAnthropic {
			c5, cancel := context.WithTimeout(ctx, 5*time.Second)
			var listed []session.ListedModel
			listed, err = session.RefreshModels(c5, key, base, name)
			cancel()
			for _, m := range listed {
				models = append(models, auth.Model{Slug: m.Slug, Name: orStr(m.DisplayName, m.Slug)})
			}
		} else {
			models, err = store.ListModels(ctx, key, base)
		}
	}
	if err != nil {
		a.errorf("Could not list the models: %v", err)
		return 1
	}
	for _, m := range models {
		if m.Name == m.Slug || m.Name == "" {
			a.printf("%s", m.Slug)
		} else {
			a.printf("%s  (%s)", m.Slug, m.Name)
		}
	}
	return 0
}

func (a *app) cmdSessions(args *args) int {
	action := args.str("action")
	if action == "rm" || action == "export" {
		d := ""
		if id := args.str("id"); id != "" {
			d = session.Find(id)
		}
		if d == "" {
			a.errorf("No single session matches '%s' (see `freehand sessions`).", args.str("id"))
			return 1
		}
		if action == "export" {
			out := args.str("output")
			html := args.flag("html") || strings.HasSuffix(strings.ToLower(out), ".html") ||
				strings.HasSuffix(strings.ToLower(out), ".htm")
			if html {
				a.errorf("Export as a web page is not available yet; export Markdown instead (-o FILE.md).")
				return 2
			}
			text := session.ExportMarkdown(d, 0)
			if out != "" {
				if err := os.WriteFile(out, []byte(text), 0o644); err != nil {
					a.errorf("%v", err)
					return 1
				}
				a.printf("Exported to %s", out)
			} else {
				a.printf("%s", text)
			}
			return 0
		}
		if !args.flag("yes") {
			in, _ := session.ReadInfo(d)
			fmt.Fprintf(a.stdout, "Delete session %s (%s)? [y/N] ", filepath.Base(d), orStr(in.Title, "untitled"))
			line, _ := a.in.readLine()
			if strings.ToLower(strings.TrimSpace(line)) != "y" {
				return 1
			}
		}
		if err := session.Remove(d); err != nil {
			a.errorf("%v", err)
			return 1
		}
		a.printf("Deleted %s", filepath.Base(d))
		return 0
	}
	rows := session.All()
	if !args.flag("all") {
		var here []session.Info
		for _, r := range rows {
			if r.Cwd == a.cwd {
				here = append(here, r)
			}
		}
		rows = here
	}
	limit := args.int("limit")
	for i, r := range rows {
		if i >= limit {
			break
		}
		where := ""
		if args.flag("all") {
			where = "  " + r.Cwd
		}
		a.printf("%s  %s  %4d calls  %6.2fM in  %s%s", r.ID, r.Updated.Format("2006-01-02 15:04"),
			r.Meta.Get("model_calls").Int(), float64(r.Meta.Get("input_tokens").Int())/1e6,
			session.Clip(orStr(r.Title, "(untitled)"), 60), where)
	}
	if len(rows) == 0 {
		if args.flag("all") {
			a.printf("No sessions yet.")
		} else {
			a.printf("No sessions here yet.")
		}
	}
	return 0
}

// ---- doctor, gc ------------------------------------------------------------------------------------------- //

func dirBytes(path string) int64 {
	st, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	if !st.IsDir() {
		return st.Size()
	}
	var total int64
	_ = filepath.WalkDir(path, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if info, err := d.Info(); err == nil {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func fmtBytes(n int64) string {
	f := float64(n)
	for _, unit := range []string{"B", "KB", "MB", "GB"} {
		if f < 1024 || unit == "GB" {
			if unit == "B" {
				return fmt.Sprintf("%d B", n)
			}
			return fmt.Sprintf("%.1f %s", f, unit)
		}
		f /= 1024
	}
	return fmt.Sprintf("%d B", n)
}

func (a *app) cmdDoctor(*args) int {
	ok := true
	row := func(passed *bool, label, detail string) {
		mark := "✓"
		if passed == nil {
			mark = "!"
		} else if !*passed {
			mark, ok = "✗", false
		}
		a.printf("  %s %-16s %s", mark, label, detail)
	}
	yes, no := true, false
	a.printf("Freehand %s doctor (%s/%s, %s)", Version, runtime.GOOS, runtime.GOARCH, runtime.Version())
	if git, err := exec.LookPath("git"); err == nil {
		out, _ := exec.Command(git, "--version").Output()
		row(&yes, "git", strings.TrimSpace(string(out)))
	} else {
		row(nil, "git", "not found (/undo snapshots disabled)")
	}
	if sh, err := proc.FindShell(); err == nil {
		kinds := map[proc.Kind]string{proc.KindPOSIX: "", proc.KindGitBash: " (Git Bash)", proc.KindWSL: " (WSL)",
			proc.KindPwsh: " (pwsh)"}
		row(&yes, "shell", sh.Path+kinds[sh.Kind])
	} else {
		row(&no, "shell", err.Error())
	}
	if runtime.GOOS == "windows" {
		if pw, err := proc.FindPwsh(); err == nil {
			row(&yes, "pwsh", pw.Path+" (\"shell\": \"pwsh\" in config.json uses it)")
		} else {
			row(nil, "pwsh", "not found (only needed for \"shell\": \"pwsh\")")
		}
	}
	cfg, err := session.NewConfig(a.cwd, true, nil)
	prob := "config.json cannot be used"
	if err == nil {
		prob = session.CredentialsProblem(cfg)
	}
	if prob == "" {
		row(&yes, "credentials", "configured")
	} else {
		row(&no, "credentials", "not configured — run `freehand login` or set an API key")
	}
	for _, f := range []string{"auth.json", "web.json"} {
		p := home.Path(f)
		st, err := os.Stat(p)
		if err != nil {
			continue
		}
		if runtime.GOOS == "windows" {
			row(&yes, f, "private to your account (Windows ACL)")
			continue
		}
		mode := st.Mode().Perm()
		safe := mode&0o077 == 0
		detail := fmt.Sprintf("mode 0o%o", mode)
		if !safe {
			detail += fmt.Sprintf(" (too open; run `chmod 600 %s`)", p)
		}
		row(&safe, f, detail)
	}
	var proxies []string
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY", "NO_PROXY"} {
		if v := os.Getenv(k); v != "" {
			proxies = append(proxies, k+"="+v)
		}
	}
	row(&yes, "proxy", orStr(strings.Join(proxies, ", "), "none"))
	editor := orStr(os.Getenv("VISUAL"), orStr(os.Getenv("EDITOR"), "unset"))
	node := "no"
	if _, err := exec.LookPath("node"); err == nil {
		node = "yes"
	}
	row(&yes, "tools", fmt.Sprintf("editor=%s, node=%s", editor, node))
	sizes := []string{"sessions", "trace", "snapshots", "trash", "web.log"}
	var total int64
	var parts []string
	for _, n := range sizes {
		b := dirBytes(home.Path(n))
		total += b
		if b > 0 {
			parts = append(parts, n+" "+fmtBytes(b))
		}
	}
	detail := "0 B (empty)"
	if len(parts) > 0 {
		detail = fmt.Sprintf("%s (%s)", fmtBytes(total), strings.Join(parts, ", "))
	}
	if total > 1_000_000_000 {
		row(nil, "disk", detail+" — run `freehand gc`")
	} else {
		row(&yes, "disk", detail)
	}
	if ok {
		return 0
	}
	return 1
}

func (a *app) cmdGC(args *args) int {
	days := math.Max(0, args.float("days"))
	cutoff := time.Now().Add(-time.Duration(days * 86400 * float64(time.Second)))
	dry := args.flag("dry_run")
	var freed int64
	var actions []string
	remove := func(path, label string) {
		size := dirBytes(path)
		freed += size
		verb := "removed"
		if dry {
			verb = "would remove"
		}
		actions = append(actions, fmt.Sprintf("  %s %s (%s)", verb, label, fmtBytes(size)))
		if !dry {
			_ = os.RemoveAll(path)
		}
	}
	trashed := map[string]bool{}
	if ents, err := os.ReadDir(home.TrashPath()); err == nil {
		for _, e := range ents {
			p := filepath.Join(home.TrashPath(), e.Name())
			when := time.Time{}
			if st, err := os.Stat(filepath.Join(p, session.TrashedAt)); err == nil {
				when = st.ModTime()
			} else if st, err := os.Stat(p); err == nil {
				when = st.ModTime()
			}
			if when.Before(cutoff) {
				remove(p, "trash/"+e.Name())
				continue
			}
			trashed[e.Name()] = true
			if i := strings.LastIndex(e.Name(), "-"); i > 0 {
				tail := e.Name()[i+1:]
				if _, err := strconv.Atoi(tail); err == nil && len(tail) == 10 {
					trashed[e.Name()[:i]] = true
				}
			}
		}
	}
	known := map[string]bool{}
	for k := range trashed {
		known[k] = true
	}
	sessEnts, _ := os.ReadDir(session.Dir())
	for _, e := range sessEnts {
		if e.IsDir() {
			known[e.Name()] = true
		}
	}
	if ents, err := os.ReadDir(home.TracePath()); err == nil {
		for _, e := range ents {
			if e.IsDir() && !known[e.Name()] {
				remove(filepath.Join(home.TracePath(), e.Name()), "trace/"+e.Name()+" (orphaned)")
			}
		}
	}
	for _, e := range sessEnts {
		d := filepath.Join(session.Dir(), e.Name())
		out := filepath.Join(d, "log", "outputs")
		files, err := os.ReadDir(out)
		if err != nil {
			continue
		}
		var mtime time.Time
		if st, err := os.Stat(home.Session(d).Meta()); err == nil {
			mtime = st.ModTime()
		} else if st, err := os.Stat(d); err == nil {
			mtime = st.ModTime()
		} else {
			continue
		}
		if mtime.Before(cutoff) && len(files) > 0 {
			remove(out, "sessions/"+e.Name()+"/log/outputs")
		}
	}
	if ents, err := os.ReadDir(home.SnapshotsPath()); err == nil {
		_, gitErr := exec.LookPath("git")
		for _, e := range ents {
			repo := filepath.Join(home.SnapshotsPath(), e.Name())
			if !e.IsDir() {
				continue
			}
			if b, err := os.ReadFile(filepath.Join(repo, "workdir")); err == nil {
				target := strings.TrimSpace(string(b))
				st, _ := os.Stat(repo)
				if _, err := os.Stat(target); errors.Is(err, fs.ErrNotExist) && st != nil && st.ModTime().Before(cutoff) {
					remove(repo, "snapshots/"+e.Name()+" (missing workdir)")
					continue
				}
			}
			if _, err := os.Stat(filepath.Join(repo, "HEAD")); err == nil && !dry && gitErr == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				_ = exec.CommandContext(ctx, "git", "--git-dir="+repo, "gc", "--auto", "--quiet").Run()
				cancel()
			}
		}
	}
	logs, _ := filepath.Glob(home.Path("web.log.*"))
	sort.Strings(logs)
	for _, l := range logs {
		remove(l, filepath.Base(l))
	}
	if len(actions) > 0 {
		a.printf("%s", strings.Join(actions, "\n"))
		verb := "Freed"
		if dry {
			verb = "Would free"
		}
		a.printf("%s %s.", verb, fmtBytes(freed))
	} else {
		a.printf("Nothing to clean (threshold: %s days).", strconv.FormatFloat(args.float("days"), 'g', -1, 64))
	}
	return 0
}
