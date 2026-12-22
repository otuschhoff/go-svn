package main

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/otuschhoff/go-svn/config"
	"github.com/otuschhoff/go-svn/internal/buildinfo"
	"github.com/otuschhoff/go-svn/internal/errctx"
)

func (cmd *command) help(targets []string) {
	name := programName()
	// Leave .svn, svn: properties and URL schemes intact.
	brand := strings.NewReplacer(" svn ", " "+name+" ", "'svn ", "'"+name+" ", " svn's", " "+name+"'s")
	if len(targets) == 0 {
		fmt.Fprint(cmd.stdout, brand.Replace(generalHelp))
		return
	}
	for _, target := range targets {
		command := canonicalCommand(target)
		body, ok := commandHelp[command]
		if !ok {
			fmt.Fprintf(cmd.stderr, "%q: unknown command.\n\n", target)
			continue
		}
		fmt.Fprintln(cmd.stdout, brand.Replace(body))
		cmd.printOptionHelp(command, brand)
		if cmd.global.verbose {
			fmt.Fprint(cmd.stdout, "\n", globalHelp)
		} else {
			fmt.Fprint(cmd.stdout, "\n(Use '-v' to show global and experimental options.)\n\n")
		}
	}
}

func (cmd *command) printOptionHelp(command string, brand *strings.Replacer) {
	options := acceptedOptions[command]
	if options == "" {
		return
	}
	fmt.Fprintln(cmd.stdout, "\nValid options:")
	for option := range strings.FieldsSeq(options) {
		if option == "x-viewspec" {
			if !cmd.global.verbose {
				continue
			}
			fmt.Fprintln(cmd.stdout, "\nExperimental options:")
		}
		line := optionHelp[command+" "+option]
		if line == "" {
			line = optionHelp[option]
		}
		fmt.Fprintln(cmd.stdout, brand.Replace(line))
	}
}

// svn/help-cmd.c: this warning belongs to the version footer, not stderr.
func plaintextWarning(cfg *config.Config) (bool, error) {
	if runtime.GOOS == "windows" {
		return false, nil
	}
	creds, err := cfg.GetBool("auth", "store-auth-creds", true)
	if err != nil {
		return false, errctx.Wrap("read auth cache setting", err)
	}
	passwords, err := cfg.GetBool("auth", "store-passwords", true)
	if err != nil {
		return false, errctx.Wrap("read password cache setting", err)
	}
	value := cfg.GetFile("servers", "global", "store-plaintext-passwords", "ask")
	if strings.EqualFold(value, "ask") {
		return false, nil
	}
	plain, err := config.ParseBool(value, false)
	return creds && passwords && plain, errctx.Wrap("parse plaintext storage setting", err)
}

func (cmd *command) printVersion() error {
	out := cmd.stdout
	ver := buildinfo.String()
	if cmd.global.quiet {
		fmt.Fprintln(out, ver)
		return nil
	}
	cfg := cmd.client.Callbacks.Config
	warn, err := plaintextWarning(cfg)
	if err != nil {
		return err
	}
	host := runtime.GOARCH + "-" + runtime.GOOS
	fmt.Fprintf(out, `%s, version %s (Go client)
   compiled with %s for %s

Copyright (C) 2026 The Apache Software Foundation.
This software consists of contributions made by many people;
see the NOTICE file for more information.
Subversion is open source software, see https://subversion.apache.org/

`, programName(), ver, runtime.Version(), host)
	if warn {
		fmt.Fprint(out, "WARNING: Plaintext password storage is enabled!\n\n")
	}
	fmt.Fprint(out, `Supported working copy (WC) formats:

* WC format 31, compatible with Subversion v1.8 and newer
* WC format 32, compatible with Subversion v1.15 and newer

The following repository access (RA) modules are available:

* ra_svn : Module for accessing a repository using the svn network protocol.
  - handles 'svn' scheme
  - handles 'svn+ssh' scheme
* ra_local : Module for accessing a repository on local disk.
  - handles 'file' scheme
* ra_serf : Module for accessing a repository via WebDAV protocol using Go net/http.
  - handles 'http' scheme
  - handles 'https' scheme

The following authentication credential caches are available:

`)
	if dir := cfg.Directory(); dir != "" {
		fmt.Fprintln(out, "* Plaintext cache in", dir)
	}
	fmt.Fprintln(out)
	if cmd.global.verbose {
		fmt.Fprintln(out, "System information:\n\n* running on", host)
		if info, ok := debug.ReadBuildInfo(); ok {
			fmt.Fprintln(out, "* linked dependencies:")
			fmt.Fprintln(out, "  -", info.GoVersion)
			for _, dep := range info.Deps {
				if dep.Replace != nil {
					dep = dep.Replace
				}
				fmt.Fprintln(out, "  -", dep.Path, dep.Version)
			}
		}
	}
	return nil
}
