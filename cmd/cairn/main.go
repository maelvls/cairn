// Command cairn is the Cairn artifact server and its client CLI.
package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"

	"github.com/aloisdeniel/cairn/internal/client"
)

const usage = `cairn — self-hosted artifact server and client

Server:
  cairn serve            Run the server
  cairn backup           Snapshot a data directory (live-safe)

Client:
  cairn login            Authenticate against a server
  cairn logout           Forget stored credentials
  cairn whoami           Show the authenticated user
  cairn artifact         Manage artifacts (list|create|show|update|delete)
  cairn push             Upload a directory as a new (or replaced) version
  cairn comments         Read, watch and answer feedback left in the viewer (list|watch|add|resolve)
  cairn db               Run SQL against a version's shared database, or watch one (query|watch)
  cairn files            Manage a version's file storage (list|put|get|delete)
  cairn open             Print (or open) an artifact URL
  cairn watch            Print what people do on an artifact (comments, database writes), for an agent to react to
  cairn pull             Download a version's published files into a directory
  cairn skill            Install the agent skills shipped with cairn (list|install|show)

Run 'cairn <command> -h' for command flags. Client commands honor
CAIRN_HOST and CAIRN_API_KEY for headless use.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "serve":
		err = runServe(args)
	case "login":
		err = runLogin(args)
	case "logout":
		err = runLogout(args)
	case "whoami":
		err = runWhoami(args)
	case "artifact":
		err = runArtifact(args)
	case "push":
		err = runPush(args)
	case "comments":
		err = runComments(args)
	case "db":
		err = runDB(args)
	case "files":
		err = runFiles(args)
	case "open":
		err = runOpen(args)
	case "watch":
		err = runWatch(args)
	case "pull":
		err = runPull(args)
	case "skill":
		err = runSkill(args)
	case "backup":
		err = runBackup(args)
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
			fmt.Fprintln(os.Stderr, "hint: run 'cairn login --host <url>' (logins expire after a week unused), or set CAIRN_API_KEY")
		}
		os.Exit(1)
	}
}

// envOr returns the environment value or a default.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
