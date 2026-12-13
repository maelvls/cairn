package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aloisdeniel/cairn/internal/client"
	"github.com/aloisdeniel/cairn/internal/store"
	"github.com/aloisdeniel/cairn/internal/versiondb"
	"golang.org/x/term"
)

// splitLeadingArg peels a leading positional argument off args so commands
// accept both "cairn push <dir> --flags" and "cairn push --flags <dir>"
// (Go's flag package stops parsing at the first positional otherwise).
func splitLeadingArg(args []string) (string, []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

// leadOrArg resolves the positional argument from either position.
func leadOrArg(lead string, fs *flag.FlagSet) string {
	if lead != "" {
		return lead
	}
	return fs.Arg(0)
}

func runLogin(args []string) error {
	// The server may come first, as in 'cairn login cairn.example.com --code'.
	var lead string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		lead, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: cairn login [server] [flags]\n\nThe server is remembered: next time, plain 'cairn login' is enough.")
		fs.PrintDefaults()
	}
	host := fs.String("host", envOr("CAIRN_HOST", loadConfig().Host), "server URL, e.g. cairn.example.com (also the first argument; remembered after login)")
	email := fs.String("email", "", "account email: sign in from the terminal instead of the browser")
	password := fs.String("password", "", "password (with --email; prompted when omitted)")
	confirmFlag := fs.String("confirm", "", "password confirmation (first login only, for non-interactive use)")
	codeFlag := fs.Bool("code", remoteTerminal(), "sign in with a code pasted from the browser (default when no browser can reach this machine, e.g. over SSH)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if a := leadOrArg(lead, fs); a != "" {
		*host = a
	}
	if *host == "" {
		fmt.Print("Cairn server (e.g. cairn.example.com): ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		*host = strings.TrimSpace(line)
		if *host == "" {
			if err == nil {
				err = errors.New("no server given")
			}
			return fmt.Errorf("%w: run 'cairn login <server>'", err)
		}
	}
	*host = normalizeHost(*host)
	// Sign in through the browser (password, Google or local mode alike)
	// unless credentials are given for non-interactive use; Google servers
	// have no password sign-in, so always the browser. Servers older than
	// browser sign-in have no /api/auth/config: password prompt.
	if ac, err := client.New(*host, "").AuthConfig(); err == nil {
		if ac.Google || (*email == "" && *password == "" && *confirmFlag == "") {
			if *email != "" || *password != "" {
				fmt.Fprintln(os.Stderr, "this server uses Google sign-in: ignoring --email/--password")
			}
			if *codeFlag {
				return codeLogin(*host)
			}
			return browserLogin(*host)
		}
	}
	reader := bufio.NewReader(os.Stdin)
	if *email == "" {
		fmt.Print("email: ")
		line, err := reader.ReadString('\n')
		if err != nil {
			return err
		}
		*email = strings.TrimSpace(line)
	}
	confirm := *confirmFlag
	if *password == "" {
		p, err := readPassword("password: ")
		if err != nil {
			return err
		}
		*password = p
	}
	c := client.New(*host, "")
	out, err := c.Login(*email, *password, confirm)
	if err != nil && strings.Contains(err.Error(), "first login") {
		// Unclaimed account: this login sets the password.
		fmt.Println("First login: this password will become your account password.")
		confirm, err = readPassword("confirm password: ")
		if err != nil {
			return err
		}
		out, err = c.Login(*email, *password, confirm)
	}
	if err != nil {
		return err
	}
	if err := saveLogin(c.Host, out.Token); err != nil {
		return err
	}
	fmt.Printf("logged in to %s as %s\n", c.Host, out.User.Email)
	return nil
}

// browserLogin signs in through the browser: the server's /auth/cli page
// (behind the server's sign-in) hands a token to a listener on 127.0.0.1, checked
// against a random state.
func browserLogin(host string) error {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	state := hex.EncodeToString(b)
	port := ln.Addr().(*net.TCPAddr).Port
	c := client.New(host, "")
	loginURL := fmt.Sprintf("%s/auth/cli?port=%d&state=%s", c.Host, port, state)

	tokens := make(chan string, 1)
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			if r.URL.Path != "/callback" || q.Get("state") != state || q.Get("token") == "" {
				http.Error(w, "unexpected request", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<!doctype html><meta charset=utf-8><title>Cairn</title><p style='font-family:sans-serif'>Signed in. You can close this tab and go back to the terminal.</p>")
			select {
			case tokens <- q.Get("token"):
			default:
			}
		}),
	}
	go srv.Serve(ln)
	defer srv.Close()

	fmt.Printf("Opening %s\nIf no browser opens, visit that URL.\n", loginURL)
	openBrowser(loginURL)

	var token string
	select {
	case token = <-tokens:
	case <-time.After(5 * time.Minute):
		return errors.New("timed out waiting for the browser sign-in")
	}
	c.Token = token
	me, err := c.Me()
	if err != nil {
		return err
	}
	if err := saveLogin(c.Host, token); err != nil {
		return err
	}
	fmt.Printf("logged in to %s as %s\n", c.Host, me.Email)
	return nil
}

// normalizeHost adds the scheme people leave out: https, except for
// localhost and loopback addresses.
func normalizeHost(h string) string {
	h = strings.TrimSuffix(strings.TrimSpace(h), "/")
	if strings.Contains(h, "://") {
		return h
	}
	name := h
	if i := strings.LastIndex(name, ":"); i > 0 && !strings.Contains(name[i:], "]") {
		name = name[:i]
	}
	if name == "localhost" || strings.HasPrefix(name, "127.") || name == "[::1]" {
		return "http://" + h
	}
	return "https://" + h
}

// remoteTerminal guesses that a browser opened from here could not reach
// this machine's 127.0.0.1: an SSH session, or Linux with no display (a
// terminal app on a phone talking to a server).
func remoteTerminal() bool {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != "" {
		return true
	}
	return runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == ""
}

// codeLogin signs in without a loopback listener: the server's /auth/cli
// page, opened on any device, shows a short code to type here, which only
// this state can redeem.
func codeLogin(host string) error {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	state := hex.EncodeToString(b)
	c := client.New(host, "")
	loginURL := fmt.Sprintf("%s/auth/cli?state=%s", c.Host, state)
	fmt.Printf("To sign in, open this link on any device (your phone works):\n\n  %s\n\nThen tap \"Authorize the CLI\" and enter the code it shows.\n\n", loginURL)
	reader := bufio.NewReader(os.Stdin)
	for {
		fmt.Print("Code: ")
		line, err := reader.ReadString('\n')
		code := strings.TrimSpace(line)
		if code == "" {
			if err != nil {
				return errors.New("no code entered (stdin closed); run 'cairn login' again, or set CAIRN_API_KEY")
			}
			continue
		}
		token, rerr := c.CLICode(state, code)
		if rerr != nil {
			if err != nil {
				return fmt.Errorf("that code didn't work: %w", rerr)
			}
			fmt.Fprintln(os.Stderr, "That code didn't work (wrong, already used, or older than 10 minutes). Try again, or reload the page for a new one.")
			continue
		}
		c.Token = token
		me, err := c.Me()
		if err != nil {
			return err
		}
		if err := saveLogin(c.Host, token); err != nil {
			return err
		}
		fmt.Printf("Logged in to %s as %s\n", c.Host, me.Email)
		return nil
	}
}

func openBrowser(u string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	_ = cmd.Start()
}

func readPassword(prompt string) (string, error) {
	fmt.Print(prompt)
	if term.IsTerminal(int(syscall.Stdin)) {
		b, err := term.ReadPassword(int(syscall.Stdin))
		fmt.Println()
		return string(b), err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimRight(line, "\r\n"), err
}

func runLogout(args []string) error {
	cfg := loadConfig()
	cfg.Token = ""
	if err := saveConfig(cfg); err != nil {
		return err
	}
	fmt.Println("logged out")
	return nil
}

func runWhoami(args []string) error {
	fs := flag.NewFlagSet("whoami", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	me, err := c.Me()
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(me)
	}
	role := "user"
	if me.IsAdmin {
		role = "admin"
	}
	fmt.Printf("%s (%s) — %s on %s\n", me.Email, me.Name, role, c.Host)
	return nil
}

const artifactUsage = `usage: cairn artifact <list|create|show|update|delete> [flags]
Run 'cairn artifact <sub> -h' for a subcommand's flags.`

func runArtifact(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", artifactUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return artifactList(rest)
	case "create":
		return artifactCreate(rest)
	case "show":
		return artifactShow(rest)
	case "update":
		return artifactUpdate(rest)
	case "delete":
		return artifactDelete(rest)
	case "-h", "--help", "help":
		fmt.Println(artifactUsage)
		return nil
	default:
		return fmt.Errorf("unknown artifact subcommand %q\n%s", sub, artifactUsage)
	}
}

func artifactList(args []string) error {
	fs := flag.NewFlagSet("artifact list", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	as, err := c.ListArtifacts()
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(as)
	}
	for _, a := range as {
		vis := "private"
		if a.Public {
			vis = "public"
		}
		fmt.Printf("%s  %-24s  %-7s  %s\n", a.ID, a.Name, vis, a.Description)
	}
	return nil
}

func artifactCreate(args []string) error {
	fs := flag.NewFlagSet("artifact create", flag.ExitOnError)
	name := fs.String("name", "", "artifact name (required)")
	description := fs.String("description", "", "artifact description")
	public := fs.Bool("public", false, "anyone can view without login")
	resource := fs.String("resource", "", "associated resource as type=value (e.g. claude-session=abc)")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *name == "" {
		return fmt.Errorf("--name is required")
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.CreateArtifact(*name, *description, *public)
	if err != nil {
		return err
	}
	if *resource != "" {
		typ, value, ok := strings.Cut(*resource, "=")
		if !ok {
			return fmt.Errorf("--resource must be type=value")
		}
		if err := c.AddResource(a.ID, typ, value); err != nil {
			return err
		}
	}
	if *jsonOut {
		return printJSON(a)
	}
	fmt.Printf("created artifact %s (%s)\n", a.Name, a.ID)
	return nil
}

func artifactShow(args []string) error {
	fs := flag.NewFlagSet("artifact show", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "JSON output")
	lead, rest := splitLeadingArg(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	target := leadOrArg(lead, fs)
	if target == "" {
		return fmt.Errorf("usage: cairn artifact show <id|name>")
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(target)
	if err != nil {
		return err
	}
	versions, err := c.ListVersions(a.ID)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(map[string]any{"artifact": a, "versions": versions})
	}
	vis := "private"
	if a.Public {
		vis = "public"
	}
	fmt.Printf("%s (%s, %s)\n%s\n", a.Name, a.ID, vis, a.Description)
	for _, res := range a.Resources {
		fmt.Printf("  resource %s = %s\n", res.Type, res.Value)
	}
	fmt.Printf("versions (%d):\n", len(versions))
	for _, v := range versions {
		fmt.Printf("  #%d  %s  %-16s  %s\n", v.Seq, v.ID, v.Name, v.Changelog)
	}
	return nil
}

func artifactUpdate(args []string) error {
	fs := flag.NewFlagSet("artifact update", flag.ExitOnError)
	name := fs.String("name", "", "new name")
	description := fs.String("description", "", "new description")
	public := fs.String("public", "", "set visibility: true or false")
	slug := fs.String("slug", "", "short address /<slug> (lowercase letters, digits, dashes); earlier slugs keep working")
	noSlug := fs.Bool("no-slug", false, "remove the current slug (earlier links keep working)")
	jsonOut := fs.Bool("json", false, "JSON output")
	lead, rest := splitLeadingArg(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	target := leadOrArg(lead, fs)
	if target == "" {
		return fmt.Errorf("usage: cairn artifact update <id|name|slug> [flags]")
	}
	if *slug != "" && *noSlug {
		return fmt.Errorf("--slug and --no-slug are exclusive")
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(target)
	if err != nil {
		return err
	}
	fields := map[string]any{}
	if *name != "" {
		fields["name"] = *name
	}
	if *description != "" {
		fields["description"] = *description
	}
	if *public != "" {
		fields["public"] = *public == "true"
	}
	switch {
	case *slug != "":
		fields["slug"] = *slug
	case *noSlug:
		fields["slug"] = ""
	}
	updated, err := c.UpdateArtifact(a.ID, fields)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(updated)
	}
	fmt.Printf("updated artifact %s\n", updated.ID)
	if updated.Slug != "" {
		fmt.Printf("short address: %s/%s\n", strings.TrimRight(c.Host, "/"), updated.Slug)
	}
	return nil
}

func artifactDelete(args []string) error {
	fs := flag.NewFlagSet("artifact delete", flag.ExitOnError)
	lead, rest := splitLeadingArg(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	target := leadOrArg(lead, fs)
	if target == "" {
		return fmt.Errorf("usage: cairn artifact delete <id|name>")
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(target)
	if err != nil {
		return err
	}
	if err := c.DeleteArtifact(a.ID); err != nil {
		return err
	}
	fmt.Printf("deleted artifact %s (%s)\n", a.Name, a.ID)
	return nil
}

// genericDirs are build output folders: an artifact named after one of them
// says nothing, so `cairn push` names it after the parent folder instead.
var genericDirs = map[string]bool{"dist": true, "build": true, "out": true, "public": true, "site": true, "www": true, "html": true, ".": true}

// defaultArtifactName names a new artifact after the pushed directory.
func defaultArtifactName(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	name := filepath.Base(abs)
	if genericDirs[strings.ToLower(name)] {
		if parent := filepath.Base(filepath.Dir(abs)); parent != "/" && parent != "." {
			name = parent
		}
	}
	return name
}

func runPush(args []string) error {
	fs := flag.NewFlagSet("push", flag.ExitOnError)
	artifact := fs.String("artifact", "", "target artifact id or name (default: the artifact this directory was last pushed to, else a new one named after it)")
	create := fs.Bool("create", false, "create the --artifact when it does not exist")
	public := fs.Bool("public", false, "when creating: make the new artifact public")
	name := fs.String("name", "", "version name")
	changelog := fs.String("changelog", "", "version changelog")
	overwrite := fs.String("overwrite", "", "replace this version id ('latest' targets the newest) instead of creating a new version")
	openFlag := fs.Bool("open", false, "open the viewer in the browser afterwards")
	jsonOut := fs.Bool("json", false, "JSON output")
	lead, rest := splitLeadingArg(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	dir := leadOrArg(lead, fs)
	if dir == "" {
		return fmt.Errorf("usage: cairn push <dir> [--artifact <id|name> [--create]] [--name v1] [--changelog ...] [--overwrite <vid|latest>] [--open]")
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a directory", dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.html")); err != nil {
		return fmt.Errorf("%s does not contain an index.html", dir)
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	var a *store.Artifact
	switch {
	case *artifact != "":
		a, err = c.ResolveArtifact(*artifact)
		if err != nil {
			if !*create {
				return fmt.Errorf("%w (use --create to create it)", err)
			}
			a, err = c.CreateArtifact(*artifact, "", *public)
			if err != nil {
				return err
			}
		}
	default:
		// Like re-publishing the same file in Claude: the same directory
		// goes to the same artifact.
		if id := pushedArtifact(c.Host, dir); id != "" {
			if a, err = c.GetArtifact(id); err != nil {
				var apiErr *client.APIError
				if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
					return err
				}
				a = nil // deleted since: start over
			}
		}
		if a == nil {
			if *overwrite != "" {
				return fmt.Errorf("--overwrite needs --artifact: %s was never pushed to %s", dir, c.Host)
			}
			a, err = c.CreateArtifact(defaultArtifactName(dir), "", *public)
			if err != nil {
				return err
			}
			if !*jsonOut {
				fmt.Printf("created artifact %s (%s)\n", a.Name, a.ID)
			}
		}
	}
	versionID := ""
	if *overwrite == "latest" {
		versions, err := c.ListVersions(a.ID)
		if err != nil {
			return err
		}
		if len(versions) == 0 {
			return fmt.Errorf("--overwrite latest: artifact has no versions yet")
		}
		versionID = versions[0].ID
	} else {
		versionID = *overwrite
	}
	v, err := c.Push(a.ID, versionID, dir, *name, *changelog)
	if err != nil {
		return err
	}
	rememberPush(c.Host, dir, a.ID)
	viewer := fmt.Sprintf("%s/shared/%s", c.Host, a.ID)
	// The full-screen link to hand out follows the latest version, so it stays
	// valid after the next push; the pinned one is there for when this exact
	// version matters.
	latestURL := fmt.Sprintf("%s/artifacts/%s/latest/", c.Host, a.ID)
	versionURL := fmt.Sprintf("%s/artifacts/%s/%s/", c.Host, a.ID, v.ID)
	if *openFlag {
		openBrowser(viewer)
	}
	if *jsonOut {
		return printJSON(map[string]any{
			"artifact":    a,
			"version":     v,
			"url":         latestURL,
			"version_url": versionURL,
			"viewer_url":  viewer,
		})
	}
	fmt.Printf("pushed %s as version #%d of %s (%s)\n", dir, v.Seq, a.Name, v.ID)
	fmt.Printf("  viewer:       %s\n", viewer)
	fmt.Printf("  full screen:  %s  (always the latest version)\n", latestURL)
	fmt.Printf("  this version: %s\n", versionURL)
	if cs, err := c.ListComments(a.ID, "open"); err == nil {
		if n := countThreads(cs); n > 0 {
			fmt.Printf("  %d open comment thread(s): cairn comments list %s\n", n, a.ID)
		}
	}
	return nil
}

func countThreads(cs []*store.Comment) int {
	n := 0
	for _, c := range cs {
		if c.ParentID == "" {
			n++
		}
	}
	return n
}

// cairn comments: read and answer the feedback people leave in the viewer.

func runComments(args []string) error {
	const usage = `usage: cairn comments list <artifact> [--all|--resolved] [--json]
       cairn comments watch <artifact> [--json] [--last-event-id <id>]
       cairn comments add <artifact> "<text>" [--reply <comment-id>] [--resolve]
                          [--selector <css>] [--quote <text>] [--page <path>]
       cairn comments resolve <artifact> <comment-id> [--reopen]`
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "list", "ls":
		return commentsList(args[1:])
	case "watch":
		return commentsWatch(args[1:])
	case "add", "reply":
		return commentsAdd(args[1:])
	case "resolve":
		return commentsResolve(args[1:])
	case "-h", "--help", "help":
		fmt.Println(usage)
		return nil
	}
	return fmt.Errorf("unknown comments subcommand %q\n%s", args[0], usage)
}

// positionals parses fs over args, accepting flags before, between and
// after positional arguments.
func positionals(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func commentsList(args []string) error {
	fs := flag.NewFlagSet("comments list", flag.ExitOnError)
	all := fs.Bool("all", false, "include resolved threads")
	resolved := fs.Bool("resolved", false, "only resolved threads")
	jsonOut := fs.Bool("json", false, "JSON output")
	pos, err := positionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: cairn comments list <artifact> [--all|--resolved] [--json]")
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(pos[0])
	if err != nil {
		return err
	}
	status := "open"
	if *all {
		status = ""
	} else if *resolved {
		status = "resolved"
	}
	cs, err := c.ListComments(a.ID, status)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(cs)
	}
	if len(cs) == 0 {
		fmt.Printf("no %scomments on %s\n", map[string]string{"open": "open ", "resolved": "resolved "}[status], a.Name)
		return nil
	}
	seq := map[string]int{}
	if vs, err := c.ListVersions(a.ID); err == nil {
		for _, v := range vs {
			seq[v.ID] = v.Seq
		}
	}
	for _, cm := range byThread(cs) {
		indent := ""
		if cm.ParentID != "" {
			indent = "    ↳ "
		}
		meta := []string{byline(cm), strings.Replace(cm.CreatedAt[:min(16, len(cm.CreatedAt))], "T", " ", 1)}
		if n := seq[cm.VersionID]; n > 0 {
			meta = append(meta, fmt.Sprintf("on #%d", n))
		}
		if cm.Via == "mcp" {
			meta = append(meta, "agent")
		}
		if cm.ResolvedAt != "" {
			meta = append(meta, "resolved")
		}
		if cm.ParentID == "" {
			fmt.Println()
		}
		fmt.Printf("%s[%s] %s\n", indent, cm.ID, strings.Join(meta, " · "))
		if an := cm.Anchor; an != nil {
			// The element the thread is about: its text, then where it is.
			where := []string{}
			if an.Quote != "" {
				where = append(where, strconv.Quote(an.Quote))
			}
			if an.Selector != "" {
				where = append(where, an.Selector)
			}
			if an.Path != "" {
				where = append(where, "on "+an.Path)
			}
			fmt.Printf("  element: %s\n", strings.Join(where, " · "))
		}
		for _, line := range strings.Split(cm.Body, "\n") {
			fmt.Printf("%s  %s\n", strings.Repeat(" ", len([]rune(indent))), line)
		}
	}
	return nil
}

// byThread orders an oldest-first comment list thread by thread: each root
// followed by its replies, so a late reply is printed under its own thread.
func byThread(cs []*store.Comment) []*store.Comment {
	replies := map[string][]*store.Comment{}
	roots := map[string]bool{}
	for _, c := range cs {
		if c.ParentID == "" {
			roots[c.ID] = true
		} else {
			replies[c.ParentID] = append(replies[c.ParentID], c)
		}
	}
	out := make([]*store.Comment, 0, len(cs))
	for _, c := range cs {
		switch {
		case c.ParentID == "":
			out = append(out, c)
			out = append(out, replies[c.ID]...)
		case !roots[c.ParentID]:
			out = append(out, c) // its root is not listed
		}
	}
	return out
}

func commentsAdd(args []string) error {
	fs := flag.NewFlagSet("comments add", flag.ExitOnError)
	reply := fs.String("reply", "", "id of a comment of the thread to reply to")
	version := fs.String("version", "", "version the comment is about (default: latest)")
	resolve := fs.Bool("resolve", false, "resolve the thread after replying")
	selector := fs.String("selector", "", "start a thread about the element matching this CSS selector")
	quote := fs.String("quote", "", "start a thread about the element with this text (300 characters max)")
	page := fs.String("page", "", "page of the version the element is on (default: the main page)")
	jsonOut := fs.Bool("json", false, "JSON output")
	pos, err := positionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New(`usage: cairn comments add <artifact> "<text>" [--reply <comment-id>] [--resolve] [--selector <css>] [--quote <text>] [--page <path>]`)
	}
	var anchor *store.CommentAnchor
	if *selector != "" || *quote != "" || *page != "" {
		anchor = &store.CommentAnchor{Selector: *selector, Quote: *quote, Path: *page}
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(pos[0])
	if err != nil {
		return err
	}
	vid, err := resolveVersionID(c, a.ID, *version)
	if err != nil {
		return err
	}
	cm, err := c.AddComment(a.ID, pos[1], *reply, vid, anchor)
	if err != nil {
		return err
	}
	if *resolve && cm.ParentID != "" {
		if _, err := c.ResolveComment(a.ID, cm.ID, true); err != nil {
			return err
		}
	}
	if *jsonOut {
		return printJSON(cm)
	}
	fmt.Printf("commented on %s (%s)\n", a.Name, cm.ID)
	return nil
}

// commentsWatch streams the comments SSE endpoint, printing each new
// comment as it arrives. It reconnects with exponential backoff (capped)
// on network errors, resumes with the last id seen so a reconnect does not
// repeat events it already printed, and exits cleanly on SIGINT.
func commentsWatch(args []string) error {
	fs := flag.NewFlagSet("comments watch", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "emit one JSON event per line")
	lastID := fs.String("last-event-id", "", "resume after this event id (default: start of the stream)")
	pos, err := positionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("usage: cairn comments watch <artifact> [--json] [--last-event-id <id>]")
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(pos[0])
	if err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if !*jsonOut {
		fmt.Fprintf(os.Stderr, "watching %s (%s)\n", a.Name, a.ID)
	}

	backoff := time.Second
	const backoffMax = 30 * time.Second
	cur := *lastID
	for ctx.Err() == nil {
		n, err := streamComments(ctx, c, a.ID, cur, *jsonOut)
		if err == nil || ctx.Err() != nil {
			// Server closed cleanly or we stopped: no backoff, try again.
			backoff = time.Second
		} else {
			fmt.Fprintf(os.Stderr, "watch: %v (retry in %s)\n", err, backoff)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			if backoff < backoffMax {
				backoff *= 2
				if backoff > backoffMax {
					backoff = backoffMax
				}
			}
		}
		if n != "" {
			cur = n
		}
	}
	return nil
}

// streamComments opens one SSE connection and prints events until it ends,
// returning the cursor of the last event seen so the caller can resume
// there.
func streamComments(ctx context.Context, c *client.Client, artifactID, lastEventID string, jsonOut bool) (string, error) {
	// Cancelling ctx (Ctrl-C) cancels the body read.
	resp, err := c.WatchComments(ctx, artifactID, lastEventID, "")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	r := client.NewSSEReader(resp.Body)
	lastID := lastEventID
	for {
		e, err := r.Next()
		if err != nil {
			if ctx.Err() != nil || err == io.EOF {
				return lastID, nil
			}
			return lastID, err
		}
		if e.Data == "" {
			continue
		}
		ce, err := e.AsCommentEvent()
		if err != nil {
			continue
		}
		if ce.Cursor != "" {
			lastID = ce.Cursor
		}
		if jsonOut {
			fmt.Println(e.Data) // ready frames too: their cursor resumes a watch that saw nothing
			continue
		}
		if ce.Name != "ready" {
			printCommentEvent(ce)
		}
	}
}

func printCommentEvent(e *client.CommentEvent) {
	cm, _ := e.Comment()
	if cm == nil {
		return
	}
	at := e.OccurredAt
	if i := strings.Index(at, "T"); i >= 0 && len(at) >= i+6 {
		at = at[:i] + " " + at[i+1:i+6]
	}
	who := byline(cm)
	if cm.Via == "mcp" && cm.Agent == "" {
		who += " (agent)"
	}
	switch e.Name {
	case "comment.created":
		if cm.ParentID != "" {
			fmt.Printf("%s  %s replied [%s]:\n  %s\n", at, who, cm.ID, strings.ReplaceAll(cm.Body, "\n", "\n  "))
		} else {
			fmt.Printf("%s  %s commented [%s]:\n  %s\n", at, who, cm.ID, strings.ReplaceAll(cm.Body, "\n", "\n  "))
		}
	// The thread's byline is not who resolved or reopened it: name the
	// agent that resolved it when there is one, else (as before agent names)
	// the thread's account.
	case "comment.resolved":
		if cm.ResolvedAgent != "" {
			who = cm.ResolvedAgent
		} else {
			who = cm.Author
		}
		fmt.Printf("%s  %s resolved [%s]\n", at, who, cm.ID)
	case "comment.reopened":
		fmt.Printf("%s  %s reopened [%s]\n", at, cm.Author, cm.ID)
	case "comment.updated":
		fmt.Printf("%s  %s edited [%s]:\n  %s\n", at, who, cm.ID, strings.ReplaceAll(cm.Body, "\n", "\n  "))
	default:
		fmt.Printf("%s  %s [%s]\n", at, e.Name, cm.ID)
	}
}

func commentsResolve(args []string) error {
	fs := flag.NewFlagSet("comments resolve", flag.ExitOnError)
	reopen := fs.Bool("reopen", false, "reopen the thread instead")
	pos, err := positionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New("usage: cairn comments resolve <artifact> <comment-id> [--reopen]")
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(pos[0])
	if err != nil {
		return err
	}
	if _, err := c.ResolveComment(a.ID, pos[1], !*reopen); err != nil {
		return err
	}
	if *reopen {
		fmt.Println("reopened")
	} else {
		fmt.Println("resolved")
	}
	return nil
}

const dbUsage = `usage: cairn db query --artifact <id|name> [--version <vid>] [--params '[..]'] "<sql>"
       cairn db watch --artifact <id|name> [--version <vid>] [--params '[..]']
                      [--coalesce <dur>] [--json] [--last-event-id <id>] "<sql>"`

func runDB(args []string) error {
	if len(args) == 0 {
		return errors.New(dbUsage)
	}
	switch args[0] {
	case "query":
		return dbQuery(args[1:])
	case "watch":
		return dbWatch(args[1:])
	case "-h", "--help", "help":
		fmt.Println(dbUsage)
		return nil
	default:
		return fmt.Errorf("unknown db subcommand %q\n%s", args[0], dbUsage)
	}
}

func dbQuery(args []string) error {
	fs := flag.NewFlagSet("db query", flag.ExitOnError)
	artifact := fs.String("artifact", "", "artifact id or name (required)")
	version := fs.String("version", "", "version id (default: latest)")
	paramsJSON := fs.String("params", "[]", "statement parameters as a JSON array")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *artifact == "" {
		return errors.New(dbUsage)
	}
	var params []any
	if err := json.Unmarshal([]byte(*paramsJSON), &params); err != nil {
		return fmt.Errorf("--params must be a JSON array: %w", err)
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(*artifact)
	if err != nil {
		return err
	}
	vid, err := resolveVersionID(c, a.ID, *version)
	if err != nil {
		return err
	}
	res, err := c.Query(a.ID, vid, fs.Arg(0), params)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(res)
	}
	printResult(res)
	return nil
}

// dbWatch opens a POST /db/stream SSE and prints each update as a fresh table
// (or one JSON event per line with --json). Reconnects with exponential
// backoff, resumes with Last-Event-ID, exits on SIGINT.
func dbWatch(args []string) error {
	fs := flag.NewFlagSet("db watch", flag.ExitOnError)
	artifact := fs.String("artifact", "", "artifact id or name (required)")
	version := fs.String("version", "", "version id (default: latest)")
	paramsJSON := fs.String("params", "[]", "statement parameters as a JSON array")
	coalesce := fs.Duration("coalesce", 50*time.Millisecond, "merge writes that land within this window into one update (max 5s)")
	jsonOut := fs.Bool("json", false, "emit one JSON event per line")
	lastID := fs.String("last-event-id", "", "resume after this event id (default: start of the stream)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *artifact == "" {
		return errors.New(dbUsage)
	}
	var params []any
	if err := json.Unmarshal([]byte(*paramsJSON), &params); err != nil {
		return fmt.Errorf("--params must be a JSON array: %w", err)
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(*artifact)
	if err != nil {
		return err
	}
	vid, err := resolveVersionID(c, a.ID, *version)
	if err != nil {
		return err
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if !*jsonOut {
		fmt.Fprintf(os.Stderr, "watching %s (%s) version %s\n", a.Name, a.ID, vid)
	}

	ms := coalesce.Milliseconds()
	req := client.WatchDBRequest{SQL: fs.Arg(0), Params: params, CoalesceMs: &ms}

	backoff := time.Second
	const backoffMax = 30 * time.Second
	cur := *lastID
	for ctx.Err() == nil {
		n, err := streamDB(ctx, c, a.ID, vid, req, cur, *jsonOut)
		if err == nil || ctx.Err() != nil {
			backoff = time.Second
		} else {
			fmt.Fprintf(os.Stderr, "watch: %v (retry in %s)\n", err, backoff)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			if backoff < backoffMax {
				backoff *= 2
				if backoff > backoffMax {
					backoff = backoffMax
				}
			}
		}
		if n != "" {
			cur = n
		}
	}
	return nil
}

func streamDB(ctx context.Context, c *client.Client, artifactID, versionID string, req client.WatchDBRequest, lastEventID string, jsonOut bool) (string, error) {
	resp, err := c.WatchDB(artifactID, versionID, req, lastEventID)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	go func() { <-ctx.Done(); resp.Body.Close() }()
	r := client.NewSSEReader(resp.Body)
	lastID := lastEventID
	for {
		e, err := r.Next()
		if err != nil {
			if ctx.Err() != nil || err == io.EOF {
				return lastID, nil
			}
			return lastID, err
		}
		if e.Data == "" {
			continue
		}
		if jsonOut {
			fmt.Println(e.Data)
			if e.ID != "" {
				lastID = e.ID
			}
			continue
		}
		ev, err := e.AsDBStreamEvent()
		if err != nil {
			continue
		}
		if ev.ID != "" {
			lastID = ev.ID
		}
		if ev.Error != "" {
			fmt.Fprintf(os.Stderr, "error: %s\n", ev.Error)
			continue
		}
		printDBStreamUpdate(ev)
	}
}

// printDBStreamUpdate prints one framed table per update, so a terminal reader
// can tell updates apart without scrolling past rows from the previous one.
func printDBStreamUpdate(ev *client.DBStreamEvent) {
	if ev.Result == nil {
		return
	}
	ts := time.Now().Format("15:04:05")
	if ev.OccurredAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, ev.OccurredAt); err == nil {
			ts = t.Local().Format("15:04:05")
		}
	}
	fmt.Printf("── %s · %s (%d rows", ts, ev.Name, len(ev.Result.Rows))
	if ev.Result.Truncated {
		fmt.Print(", truncated")
	}
	fmt.Println(")")
	printResult(ev.Result)
	fmt.Println()
}

// resolveVersionID returns the given version id, or the artifact's latest
// version when empty.
func resolveVersionID(c *client.Client, artifactID, version string) (string, error) {
	if version != "" {
		return version, nil
	}
	versions, err := c.ListVersions(artifactID)
	if err != nil {
		return "", err
	}
	if len(versions) == 0 {
		return "", fmt.Errorf("artifact has no versions yet")
	}
	return versions[0].ID, nil
}

func printResult(res *versiondb.Result) {
	if len(res.Columns) > 0 {
		fmt.Println(strings.Join(res.Columns, "\t"))
	}
	for _, row := range res.Rows {
		cells := make([]string, len(row))
		for i, v := range row {
			if v == nil {
				cells[i] = "NULL"
			} else {
				cells[i] = fmt.Sprint(v)
			}
		}
		fmt.Println(strings.Join(cells, "\t"))
	}
	if res.Truncated {
		fmt.Fprintln(os.Stderr, "(result truncated)")
	}
	if len(res.Rows) == 0 && res.RowsAffected > 0 {
		fmt.Printf("%d row(s) affected\n", res.RowsAffected)
	}
}

const filesUsage = `usage: cairn files list   --artifact <id|name> [--version <vid>] [--json]
       cairn files put    <local-file> --artifact <id|name> [--version <vid>] [--path <remote/path>]
       cairn files get    <remote/path> --artifact <id|name> [--version <vid>] [--out <local>]
       cairn files delete <remote/path> --artifact <id|name> [--version <vid>]
Run 'cairn files <sub> -h' for a subcommand's flags.`

func runFiles(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("%s", filesUsage)
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return filesList(rest)
	case "put":
		return filesPut(rest)
	case "get":
		return filesGet(rest)
	case "delete":
		return filesDelete(rest)
	case "-h", "--help", "help":
		fmt.Println(filesUsage)
		return nil
	default:
		return fmt.Errorf("unknown files subcommand %q\n%s", sub, filesUsage)
	}
}

// filesTarget parses the shared --artifact/--version flags and resolves them.
func filesTarget(artifact, version string) (*client.Client, string, string, error) {
	if artifact == "" {
		return nil, "", "", fmt.Errorf("--artifact is required")
	}
	c, err := apiClient()
	if err != nil {
		return nil, "", "", err
	}
	a, err := c.ResolveArtifact(artifact)
	if err != nil {
		return nil, "", "", err
	}
	vid, err := resolveVersionID(c, a.ID, version)
	if err != nil {
		return nil, "", "", err
	}
	return c, a.ID, vid, nil
}

func filesList(args []string) error {
	fs := flag.NewFlagSet("files list", flag.ExitOnError)
	artifact := fs.String("artifact", "", "artifact id or name (required)")
	version := fs.String("version", "", "version id (default: latest)")
	jsonOut := fs.Bool("json", false, "JSON output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, aid, vid, err := filesTarget(*artifact, *version)
	if err != nil {
		return err
	}
	files, err := c.ListFiles(aid, vid)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(files)
	}
	for _, f := range files {
		fmt.Printf("%10d  %s  %s\n", f.Size, f.ModifiedAt, f.Path)
	}
	return nil
}

func filesPut(args []string) error {
	fs := flag.NewFlagSet("files put", flag.ExitOnError)
	artifact := fs.String("artifact", "", "artifact id or name (required)")
	version := fs.String("version", "", "version id (default: latest)")
	remote := fs.String("path", "", "storage path (default: the local file name)")
	jsonOut := fs.Bool("json", false, "JSON output")
	lead, rest := splitLeadingArg(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	local := leadOrArg(lead, fs)
	if local == "" {
		return fmt.Errorf("usage: cairn files put <local-file> --artifact <id|name> [--version <vid>] [--path remote/path]")
	}
	f, err := os.Open(local)
	if err != nil {
		return err
	}
	defer f.Close()
	name := *remote
	if name == "" {
		name = filepath.Base(local)
	}
	c, aid, vid, err := filesTarget(*artifact, *version)
	if err != nil {
		return err
	}
	info, err := c.UploadFile(aid, vid, name, f)
	if err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(info)
	}
	fmt.Printf("uploaded %s (%d bytes)\n", info.Path, info.Size)
	return nil
}

func filesGet(args []string) error {
	fs := flag.NewFlagSet("files get", flag.ExitOnError)
	artifact := fs.String("artifact", "", "artifact id or name (required)")
	version := fs.String("version", "", "version id (default: latest)")
	out := fs.String("out", "", "write to this local file (default: stdout)")
	lead, rest := splitLeadingArg(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	name := leadOrArg(lead, fs)
	if name == "" {
		return fmt.Errorf("usage: cairn files get <remote/path> --artifact <id|name> [--version <vid>] [--out local-file]")
	}
	c, aid, vid, err := filesTarget(*artifact, *version)
	if err != nil {
		return err
	}
	body, err := c.DownloadFile(aid, vid, name)
	if err != nil {
		return err
	}
	defer body.Close()
	dst := io.Writer(os.Stdout)
	if *out != "" {
		f, err := os.Create(*out)
		if err != nil {
			return err
		}
		defer f.Close()
		dst = f
	}
	_, err = io.Copy(dst, body)
	return err
}

func filesDelete(args []string) error {
	fs := flag.NewFlagSet("files delete", flag.ExitOnError)
	artifact := fs.String("artifact", "", "artifact id or name (required)")
	version := fs.String("version", "", "version id (default: latest)")
	lead, rest := splitLeadingArg(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	name := leadOrArg(lead, fs)
	if name == "" {
		return fmt.Errorf("usage: cairn files delete <remote/path> --artifact <id|name> [--version <vid>]")
	}
	c, aid, vid, err := filesTarget(*artifact, *version)
	if err != nil {
		return err
	}
	if err := c.DeleteFile(aid, vid, name); err != nil {
		return err
	}
	fmt.Printf("deleted %s\n", name)
	return nil
}

func runOpen(args []string) error {
	fs := flag.NewFlagSet("open", flag.ExitOnError)
	version := fs.String("version", "", "specific version id")
	shared := fs.Bool("shared", false, "print the viewer URL (versions, comments, data) instead of the full-screen page")
	browser := fs.Bool("browser", false, "also open the URL in the browser")
	lead, rest := splitLeadingArg(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	target := leadOrArg(lead, fs)
	if target == "" {
		return fmt.Errorf("usage: cairn open <id|name> [--version <vid>] [--shared]")
	}
	c, err := apiClient()
	if err != nil {
		return err
	}
	a, err := c.ResolveArtifact(target)
	if err != nil {
		return err
	}
	url := c.Host
	base := "/artifacts/"
	if *shared {
		base = "/shared/"
	}
	url += base + a.ID
	switch {
	case *version != "":
		url += "/" + *version
		if !*shared {
			url += "/"
		}
	case !*shared:
		// The address /artifacts/{id} redirects to: follows the latest version.
		url += "/latest/"
	}
	fmt.Println(url)
	if *browser {
		openBrowser(url)
	}
	return nil
}

// byline names a comment's writer: its agent, with the account it used
// ("Claude (as Ann)"), else the account's name.
func byline(cm *store.Comment) string {
	if cm.Agent != "" {
		return cm.Agent + " (as " + cm.Author + ")"
	}
	return cm.Author
}
