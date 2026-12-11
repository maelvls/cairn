package main

import (
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/aloisdeniel/cairn/skills"
)

const skillUsage = `usage: cairn skill <list|install|show> [flags]

The agent skills that ship inside this cairn binary (they teach an agent such
as Claude Code to build, publish and iterate on artifacts with this CLI):

  cairn skill list                 Name and description of each skill
  cairn skill install [name...]    Copy them into ~/.claude/skills (all of
                                   them without a name); --dir for another
                                   skills folder, e.g. .claude/skills for
                                   this project only
  cairn skill show [name] [file]   Print a skill's SKILL.md (or another of
                                   its files) without installing it

Install again after updating cairn: the installed copy is replaced, so it
matches the binary. A skill installed as a symlink (to a checkout) is left
alone.
`

func runSkill(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, skillUsage)
		return fmt.Errorf("missing subcommand")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "list":
		return skillList(rest)
	case "install":
		return skillInstall(rest)
	case "show":
		return skillShow(rest)
	case "-h", "--help", "help":
		fmt.Print(skillUsage)
		return nil
	default:
		return fmt.Errorf("unknown skill subcommand %q\n\n%s", sub, skillUsage)
	}
}

// skillNames lists the embedded skill directories, sorted.
func skillNames() []string {
	entries, _ := fs.ReadDir(skills.FS, ".")
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names
}

func checkSkill(name string) error {
	for _, n := range skillNames() {
		if n == name {
			return nil
		}
	}
	return fmt.Errorf("no skill %q in this cairn (cairn skill list gives them: %s)", name, strings.Join(skillNames(), ", "))
}

// skillDescription reads the description of a SKILL.md frontmatter.
func skillDescription(name string) string {
	b, err := fs.ReadFile(skills.FS, name+"/SKILL.md")
	if err != nil {
		return ""
	}
	front, ok := strings.CutPrefix(string(b), "---\n")
	if !ok {
		return ""
	}
	front, _, _ = strings.Cut(front, "\n---")
	for _, line := range strings.Split(front, "\n") {
		if d, ok := strings.CutPrefix(line, "description:"); ok {
			return strings.TrimSpace(d)
		}
	}
	return ""
}

func skillList(args []string) error {
	fs := flag.NewFlagSet("skill list", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	for _, n := range skillNames() {
		fmt.Printf("%s\t%s\n", n, skillDescription(n))
	}
	return nil
}

func defaultSkillsDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".claude", "skills")
	}
	return filepath.Join(home, ".claude", "skills")
}

func skillInstall(args []string) error {
	fset := flag.NewFlagSet("skill install", flag.ExitOnError)
	dir := fset.String("dir", defaultSkillsDir(), "skills folder to install into")
	fset.Usage = func() {
		fmt.Fprintf(fset.Output(), "usage: cairn skill install [name...] [--dir <skills folder>]\n")
		fset.PrintDefaults()
	}
	names, rest := leadingArgs(args)
	if err := fset.Parse(rest); err != nil {
		return err
	}
	names = append(names, fset.Args()...)
	if len(names) == 0 {
		names = skillNames()
	}
	for i, n := range names {
		names[i] = currentSkillName(n)
		if err := checkSkill(names[i]); err != nil {
			return err
		}
	}
	for _, n := range names {
		msg, err := installSkill(*dir, n)
		if err != nil {
			return err
		}
		fmt.Println(msg)
		if msg := removeRenamedSkill(*dir, n); msg != "" {
			fmt.Println(msg)
		}
	}
	return nil
}

// renamedSkills maps a skill's old name to its current one, so installing the
// current one removes the old copy instead of leaving two skills that do the
// same thing.
var renamedSkills = map[string]string{"cairn-watch": "cairn"}

// currentSkillName maps an old skill name to its current one, so that
// `cairn skill install cairn-watch` keeps working after the rename.
func currentSkillName(name string) string {
	if cur, ok := renamedSkills[name]; ok {
		return cur
	}
	return name
}

// removeRenamedSkill removes dir/<old> for each old name of the skill name: a
// copied directory, or a symlink whose checkout no longer has it. A symlink
// that still resolves is left alone, like installSkill does.
func removeRenamedSkill(dir, name string) string {
	var msgs []string
	for old, cur := range renamedSkills {
		if cur != name {
			continue
		}
		p := filepath.Join(dir, old)
		fi, err := os.Lstat(p)
		if err != nil {
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if _, err := os.Stat(p); err == nil {
				continue
			}
		}
		if err := os.RemoveAll(p); err != nil {
			msgs = append(msgs, fmt.Sprintf("could not remove old skill %s: %v", p, err))
			continue
		}
		msgs = append(msgs, fmt.Sprintf("removed old skill %s (now %s)", p, name))
	}
	return strings.Join(msgs, "\n")
}

// installSkill replaces dir/name with the embedded copy, so that files
// removed from the skill go away too. A symlink is left alone: it already
// follows a checkout.
func installSkill(dir, name string) (string, error) {
	dest := filepath.Join(dir, name)
	if fi, err := os.Lstat(dest); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Sprintf("%s is a symlink, leaving it alone", dest), nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// Write next to it, then swap: a failure leaves the old copy in place.
	tmp, err := os.MkdirTemp(dir, "."+name+"-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	sub, err := fs.Sub(skills.FS, name)
	if err != nil {
		return "", err
	}
	if err := os.CopyFS(tmp, sub); err != nil {
		return "", err
	}
	// embed.FS files are read-only (0444): let the user edit their copy.
	err = filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if d.IsDir() {
			mode = 0o755
		}
		return os.Chmod(p, mode)
	})
	if err != nil {
		return "", err
	}
	if err := os.RemoveAll(dest); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return "", err
	}
	return fmt.Sprintf("skill %s installed in %s", name, dest), nil
}

func skillShow(args []string) error {
	fset := flag.NewFlagSet("skill show", flag.ExitOnError)
	if err := fset.Parse(args); err != nil {
		return err
	}
	name, file := "", "SKILL.md"
	switch a := fset.Args(); len(a) {
	case 0:
		if names := skillNames(); len(names) == 1 {
			name = names[0]
		} else {
			return fmt.Errorf("usage: cairn skill show <name> [file] (skills: %s)", strings.Join(names, ", "))
		}
	case 1:
		name = a[0]
	case 2:
		name, file = a[0], a[1]
	default:
		return fmt.Errorf("usage: cairn skill show [name] [file]")
	}
	name = currentSkillName(name)
	if err := checkSkill(name); err != nil {
		return err
	}
	b, err := fs.ReadFile(skills.FS, name+"/"+file)
	if err != nil {
		var files []string
		fs.WalkDir(skills.FS, name, func(p string, d fs.DirEntry, _ error) error {
			if !d.IsDir() {
				files = append(files, strings.TrimPrefix(p, name+"/"))
			}
			return nil
		})
		return fmt.Errorf("no file %q in skill %s (files: %s)", file, name, strings.Join(files, ", "))
	}
	_, err = os.Stdout.Write(b)
	return err
}

// leadingArgs splits the positionals that come before the first flag, so
// that `cairn skill install cairn-artifact --dir x` works like Go's flag
// package would only allow as `--dir x cairn-artifact`.
func leadingArgs(args []string) ([]string, []string) {
	for i, a := range args {
		if strings.HasPrefix(a, "-") {
			return args[:i], args[i:]
		}
	}
	return args, nil
}
