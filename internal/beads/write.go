package beads

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// The bead gateway's side of bd (changes/beads-integration.md, 6. Beads from
// documents, From docver itself): docver runs bd for a signed-in user, as the Dolt
// user docver with --actor <username>. Arguments come from the service already built
// as --flag=value pairs and checked ids, so a value can never become a flag.

var actorName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ValidID says whether s can be a bead id: it starts with a letter or digit, so it
// can't be read as a flag.
func ValidID(s string) bool { return beadID.MatchString(s) }

// checkArgs refuses a positional argument that bd could read as a flag. Flags are
// passed as --name=value, whose value bd never reads as another flag.
func checkArgs(args []string) error {
	for _, a := range args {
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
			return fmt.Errorf("bd argument %q: short flags aren't passed", a)
		}
		if strings.HasPrefix(a, "--") && !strings.Contains(a, "=") && !boolFlag[a] {
			return fmt.Errorf("bd argument %q: flags are passed as --name=value", a)
		}
	}
	return nil
}

// boolFlag is the flags the gateway passes without a value.
var boolFlag = map[string]bool{"--claim": true, "--json": true, "--force": true, "--events": true}

// Write runs a bd command that changes beads, in the database's workspace, as actor
// (bd's --actor, which beads records in its audit trail). It returns bd's JSON.
func (c *Client) Write(ctx context.Context, database, actor string, args ...string) ([]byte, error) {
	if !actorName.MatchString(actor) {
		return nil, fmt.Errorf("bd actor %q: letters, digits, '.', '_' and '-'", actor)
	}
	if len(args) == 0 {
		return nil, fmt.Errorf("bd: no command")
	}
	if err := checkArgs(args[1:]); err != nil {
		return nil, err
	}
	dir, err := c.workspace(ctx, database)
	if err != nil {
		return nil, err
	}
	out, err := c.run(ctx, dir, []string{"BEADS_ACTOR=" + actor}, append(args, "--actor="+actor, "--json")...)
	if err != nil {
		return nil, err
	}
	return jsonPart(out), nil
}

// ReadJSON runs a read-only bd command (--readonly) and returns its JSON as bd gives it.
func (c *Client) ReadJSON(ctx context.Context, database string, args ...string) ([]byte, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("bd: no command")
	}
	if err := checkArgs(args[1:]); err != nil {
		return nil, err
	}
	dir, err := c.workspace(ctx, database)
	if err != nil {
		return nil, err
	}
	out, err := c.run(ctx, dir, nil, append([]string{"--readonly"}, append(args, "--json")...)...)
	if err != nil {
		return nil, err
	}
	return jsonPart(out), nil
}
