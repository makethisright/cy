package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/makethisright/cradle/internal/render"
)

const file = "[Interface]\nPrivateKey = K\nAddress = 10.64.0.2/32\nMTU = 1380\n"

func TestUp(t *testing.T) {
	var got []string
	err := up(func(s render.Step) error {
		got = append(got, strings.Join(s.Args, " "))
		if len(got) == 1 {
			return errors.New("no such device") // nothing to replace
		}
		return nil
	}, "wg0", file)
	want := []string{
		"ip link del wg0",
		"ip link add wg0 type wireguard",
		"wg setconf wg0 /dev/stdin",
		"ip link set wg0 mtu 1380",
		"ip addr add 10.64.0.2/32 dev wg0",
		"ip link set wg0 up",
	}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("err %v, ran\n%s\nwant\n%s", err, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A tunnel that is only half set up must not stay.
func TestUpFails(t *testing.T) {
	failed := errors.New("bad key")
	var last string
	err := up(func(s render.Step) error {
		last = strings.Join(s.Args, " ")
		if s.Args[0] == "wg" {
			return failed
		}
		return nil
	}, "wg0", file)
	if !errors.Is(err, failed) || last != "ip link del wg0" {
		t.Errorf("err %v, last step %q", err, last)
	}
}
