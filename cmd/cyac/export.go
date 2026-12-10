package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/archive"
)

// exportCmds are export, import and clone, which is the two in one.
func exportCmds() []*cobra.Command {
	var out string
	var creds bool
	export := &cobra.Command{
		Use:     "export <box>",
		GroupID: "box",
		Short:   "Write a box, with its disks, to a file",
		Long: `Writes box <box> to a file that cyac import makes a box of again, on
this host or another: its file, its disks as they are now (a running box's
as if its power was cut), and its exposed ports. Its own credentials go in
only with --credentials, unencrypted. Its tokens and its address don't.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeBox,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := boxName(args[0])
			if out == "" && term.IsTerminal(int(os.Stdout.Fd())) {
				return errors.New("give a file with -o, or pipe the export somewhere")
			}
			if !cmd.Flags().Changed("credentials") && interactive() {
				var err error
				if creds, err = askYes("Put "+name+"'s own credentials in the export, unencrypted?", false); err != nil {
					return err
				}
			}
			path := "/v1/boxes/" + url.PathEscape(name) + "/export"
			if creds {
				path += "?credentials=yes"
			}
			body, err := apiClient().Stream("GET", path, nil)
			if err != nil {
				return err
			}
			defer body.Close()
			if out == "" {
				_, err = io.Copy(os.Stdout, body)
				return err
			}
			f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, body)
			if err = errors.Join(err, f.Close()); err != nil {
				os.Remove(out)
			}
			return err
		},
	}
	export.Flags().StringVarP(&out, "output", "o", "", "file to write, which must not exist (default: stdout)")
	export.Flags().BoolVar(&creds, "credentials", false, "put the box's own credentials in the export")

	var name string
	var id identity
	imp := &cobra.Command{
		Use:     "import [<file>]",
		GroupID: "box",
		Short:   "Make a box from a file cyac export wrote",
		Long: `Makes a box from an export, read from <file> or stdin, named <name>
or as it was exported. --machine-id and --host-keys say whether it keeps
its machine ID and its SSH host keys (keep, the default), as a box that
moved does, or gets new ones, as a copy should. Its hostname follows a new
name. Run from a terminal, it asks for whatever the flags don't say.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			in, from, err := openExport(args)
			if err != nil {
				return err
			}
			defer in.Close()
			if interactive() {
				if !cmd.Flags().Changed("name") {
					if name, err = askName(from); err != nil {
						return err
					}
				}
				if err := id.ask(cmd); err != nil {
					return err
				}
			}
			return importBox(in, name, id)
		},
	}
	imp.Flags().StringVar(&name, "name", "", "name of the new box (default: the exported box's)")
	id.flags(imp, "keep")

	var cloneID identity
	var cloneCreds bool
	clone := &cobra.Command{
		Use:     "clone <box> <name>",
		GroupID: "box",
		Short:   "Copy a box, with its disks, to a new box",
		Long: `Copies box <box> to a new box <name>, as cyac export and cyac import
would. The copy gets its own machine ID and SSH host keys unless
--machine-id or --host-keys say keep, and its own credentials only with
--credentials. Run from a terminal, it asks for whatever the flags don't say.`,
		Args: cobra.ExactArgs(2),
		ValidArgsFunction: func(cmd *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
			if len(args) == 0 {
				return completeBox(cmd, args, "")
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			from := boxName(args[0])
			if interactive() {
				if err := cloneID.ask(cmd); err != nil {
					return err
				}
				if !cmd.Flags().Changed("credentials") {
					var err error
					if cloneCreds, err = askYes("Copy "+from+"'s own credentials too?", false); err != nil {
						return err
					}
				}
			}
			path := "/v1/boxes/" + url.PathEscape(from) + "/export"
			if cloneCreds {
				path += "?credentials=yes"
			}
			body, err := apiClient().Stream("GET", path, nil)
			if err != nil {
				return err
			}
			defer body.Close()
			return importBox(body, args[1], cloneID)
		},
	}
	clone.Flags().BoolVar(&cloneCreds, "credentials", false, "copy the box's own credentials too")
	cloneID.flags(clone, "new")

	return []*cobra.Command{export, imp, clone}
}

// identity is whether an imported box keeps the machine ID and the SSH
// host keys of the box it was exported as: keep or new.
type identity struct{ machineID, hostKeys string }

func (id *identity) flags(cmd *cobra.Command, def string) {
	cmd.Flags().StringVar(&id.machineID, "machine-id", def, "keep the box's machine ID, or give it a new one (keep|new)")
	cmd.Flags().StringVar(&id.hostKeys, "host-keys", def, "keep the box's SSH host keys, or have it make new ones (keep|new)")
}

// ask asks for what the flags of cmd didn't say.
func (id *identity) ask(cmd *cobra.Command) error {
	var err error
	if !cmd.Flags().Changed("machine-id") {
		if id.machineID, err = prompt("Machine ID: keep or new?", id.machineID, keepOrNew); err != nil {
			return err
		}
	}
	if !cmd.Flags().Changed("host-keys") {
		id.hostKeys, err = prompt("SSH host keys: keep or new?", id.hostKeys, keepOrNew)
	}
	return err
}

func keepOrNew(s string) bool { return s == "keep" || s == "new" }

// importBox sends the export in to the daemon, to make box name of.
func importBox(in io.Reader, name string, id identity) error {
	if !keepOrNew(id.machineID) || !keepOrNew(id.hostKeys) {
		return errors.New("--machine-id and --host-keys take keep or new")
	}
	q := url.Values{"machine_id": {id.machineID}, "host_keys": {id.hostKeys}}
	if name != "" {
		q.Set("name", boxName(name))
	}
	body, err := apiClient().Stream("POST", "/v1/boxes/import?"+q.Encode(), in)
	if err != nil {
		return err
	}
	defer body.Close()
	var got api.Imported
	if err := json.NewDecoder(body).Decode(&got); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "imported %s; cyac start %s starts it\n", got.Name, shortName(got.Name))
	return nil
}

// openExport opens the export file args name, or stdin, and says which
// box it holds if it can tell without reading stdin.
func openExport(args []string) (in io.ReadCloser, from string, err error) {
	if len(args) == 0 || args[0] == "-" {
		if term.IsTerminal(int(os.Stdin.Fd())) {
			return nil, "", errors.New("give a file, or pipe an export in")
		}
		return os.Stdin, "", nil
	}
	f, err := os.Open(args[0])
	if err != nil {
		return nil, "", err
	}
	a, err := archive.NewReader(f)
	if err == nil {
		from = a.Manifest.Name
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, "", fmt.Errorf("%s: %w", args[0], err)
	}
	return f, from, nil
}

// interactive says whether to ask for what flags left out: there is a
// terminal to ask on, and stdin isn't carrying data.
func interactive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
}

var stdin = bufio.NewReader(os.Stdin)

// prompt asks question on stderr until the answer is ok, or empty for def.
func prompt(question, def string, ok func(string) bool) (string, error) {
	for {
		fmt.Fprintf(os.Stderr, "%s [%s] ", question, def)
		line, err := stdin.ReadString('\n')
		if err != nil {
			return "", err
		}
		answer := strings.TrimSpace(line)
		if answer == "" {
			return def, nil
		}
		if ok(answer) {
			return answer, nil
		}
	}
}

func askYes(question string, def bool) (bool, error) {
	d := "n"
	if def {
		d = "y"
	}
	answer, err := prompt(question+" (y/n)", d, func(s string) bool { return s == "y" || s == "n" })
	return answer == "y", err
}

// askName asks for the name to import a box as, from as it was exported.
func askName(from string) (string, error) {
	return prompt("Name of the new box?", shortName(from), func(s string) bool { return s != "" })
}
