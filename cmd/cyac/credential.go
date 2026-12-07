package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"

	"github.com/makethisright/cy/internal/api"
	"github.com/makethisright/cy/internal/client"
	"github.com/makethisright/cy/internal/credential"
)

// credentialCmd is `cyac credential <sub>`.
func credentialCmd(c *client.Client, sub string, args []string) error {
	fs := flag.NewFlagSet("credential "+sub, flag.ExitOnError)
	tenant := fs.String("tenant", "", "for every box of this tenant")
	switch sub {
	case "ls":
		if pos := positional(fs, args); len(pos) == 1 {
			return credentialSlots(c, pos[0])
		} else if len(pos) > 1 {
			return errors.New("usage: cyac credential ls [--tenant <t> | <box>]")
		}
		var creds []api.Credential
		if err := c.Do("GET", "/v1/credentials?"+url.Values{"tenant": {*tenant}}.Encode(), nil, &creds); err != nil {
			return err
		}
		for _, cr := range creds {
			scope := "tenant " + cr.Tenant
			if cr.Box != "" {
				scope = "box " + cr.Box
			}
			fmt.Printf("%-24s %-20s %6d bytes  set %s\n", cr.Name, scope, cr.Size, cr.Modified.Local().Format("2006-01-02 15:04"))
		}
		return nil

	case "set":
		pos := positional(fs, args)
		box, rest, err := credentialArgs(*tenant, pos)
		if err != nil || len(rest) < 1 || len(rest) > 2 {
			return errors.New("usage: cyac credential set (--tenant <t> | <box>) <cname> [<file>]")
		}
		in := io.Reader(os.Stdin)
		if len(rest) == 2 && rest[1] != "-" {
			f, err := os.Open(rest[1])
			if err != nil {
				return err
			}
			defer f.Close()
			in = f
		}
		data, err := io.ReadAll(io.LimitReader(in, credential.MaxSize+1))
		if err != nil {
			return err
		}
		return c.Do("PUT", "/v1/credentials/"+url.PathEscape(rest[0]), api.SetCredential{Tenant: *tenant, Box: box, Data: data}, nil)

	case "rm":
		box, rest, err := credentialArgs(*tenant, positional(fs, args))
		if err != nil || len(rest) != 1 {
			return errors.New("usage: cyac credential rm (--tenant <t> | <box>) <cname>")
		}
		q := url.Values{}
		if box != "" {
			q.Set("box", box)
		} else {
			q.Set("tenant", *tenant)
		}
		return c.Do("DELETE", "/v1/credentials/"+url.PathEscape(rest[0])+"?"+q.Encode(), nil, nil)
	}
	fmt.Fprint(os.Stderr, usage)
	os.Exit(2)
	return nil
}

// credentialSlots prints the credentials box's image asks for, whose
// each one gets, and what the image says about it.
func credentialSlots(c *client.Client, box string) error {
	var slots []api.CredentialSlot
	if err := c.Do("GET", "/v1/boxes/"+url.PathEscape(box)+"/credentials", nil, &slots); err != nil {
		return err
	}
	for _, s := range slots {
		from := s.From
		if from == "" {
			from = "unset"
		}
		fmt.Printf("%-24s %-8s %s\n", s.Name, from, printable(s.About))
	}
	return nil
}

// credentialArgs takes the box off pos unless --tenant names the scope.
func credentialArgs(tenant string, pos []string) (box string, rest []string, err error) {
	if tenant != "" {
		return "", pos, nil
	}
	if len(pos) == 0 {
		return "", nil, errors.New("no box")
	}
	return pos[0], pos[1:], nil
}
