// httchat is the terminal client.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"regexp"

	"github.com/nellsavedra/httchat/internal/client"
	"github.com/nellsavedra/httchat/internal/tui"
)

const defaultProfile = "default"

// version is set when building a release; see .goreleaser.yaml.
var version = "dev"

var validProfile = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,40}$`)

func main() {
	server := flag.String("server", os.Getenv("HTTCHAT_SERVER"),
		"server address, only for this run (or set HTTCHAT_SERVER); without it, the last one you connected to")
	profile := flag.String("profile", defaultProfile, "name of the saved session; use another one to log in with a different account")
	showVersion := flag.Bool("version", false, "print the version and quit")
	flag.Parse()
	if *showVersion {
		fmt.Println("httchat", version)
		return
	}
	if err := run(*server, *profile); err != nil {
		fmt.Fprintln(os.Stderr, "httchat:", err)
		os.Exit(1)
	}
}

func run(server, profile string) error {
	if !validProfile.MatchString(profile) {
		return errors.New("a profile can only have unaccented letters, digits, dots, _ or -")
	}
	servers, err := client.NewServerStore(profile)
	if err != nil {
		return err
	}
	if server == "" {
		if server, err = servers.Load(); err != nil {
			return err
		}
	}
	device, err := os.Hostname()
	if err != nil {
		device = "terminal"
	}
	if profile != defaultProfile {
		device += " (" + profile + ")"
	}
	return tui.Run(context.Background(), tui.Options{
		Server:     server,
		SaveServer: servers.Save,
		Tokens:     func(server string) tui.Tokens { return client.NewTokenStore(server, profile) },
		Device:     device,
	})
}
