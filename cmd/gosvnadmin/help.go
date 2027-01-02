package main

const generalHelpText = `general usage: gosvnadmin SUBCOMMAND REPOS_PATH  [ARGS & OPTIONS ...]
Subversion repository administration tool.
Type 'gosvnadmin help <subcommand>' for help on a specific subcommand.
Type 'gosvnadmin --version' to see the program version and FS modules.

Available subcommands:
   create
   delrevprop
   dump
   help (?, h)
   hotcopy
   info
   load
   lslocks
   lstxns
   pack
   rmlocks
   rmtxns
   setrevprop
   setuuid
   verify
`

func canonicalSubcommand(name string) string {
	switch name {
	case "?", "h":
		return "help"
	default:
		return name
	}
}

func subcommandHelpText(name string) (string, bool) {
	switch canonicalSubcommand(name) {
	case "help":
		return `help (?, h): usage: gosvnadmin help [SUBCOMMAND...]

Describe the usage of this program or its subcommands.
`, true
	case "create":
		return `create: usage: gosvnadmin create REPOS_PATH

Create a new, empty repository at REPOS_PATH.

Valid options:
  --fs-type ARG            : type of repository: 'fsfs' (default)
  --compatible-version ARG : use repository format compatible with Subversion
                             version ARG ("1.4", "1.6", "1.8", "1.9", "1.10", "1.15")
  --pre-1.4-compatible     : create FSFS format 1 repository
  --pre-1.5-compatible     : create FSFS format 2 repository
  --pre-1.6-compatible     : create FSFS format 3 repository
`, true
	case "pack":
		return `pack: usage: gosvnadmin pack REPOS_PATH

Compact completed loose shards and revision properties in REPOS_PATH.

Valid options:
  -q [--quiet]             : no progress (only errors to stderr)
  -M [--memory-cache-size] ARG : size of the FSFS read cache in MiB (default: 16)
`, true
	case "verify":
		return `verify: usage: gosvnadmin verify REPOS_PATH

Verify the data stored in the repository.

Valid options:
  -r [--revision] ARG      : specify revision number ARG (or X:Y range)
  -q [--quiet]             : no progress (only errors to stderr)
  -M [--memory-cache-size] ARG : size of the FSFS read cache in MiB (default: 16)
  --metadata-only          : verify revision trailers/manifests or L2P/P2L indexes only
  --skip-rep-cache         : skip walking and re-hashing db/rep-cache.db rows
`, true
	case "lstxns":
		return `lstxns: usage: gosvnadmin lstxns REPOS_PATH

Print the names of uncommitted transactions. With -rN skip the output
of those that have a base revision more recent than rN.

Valid options:
  -r [--revision] ARG      : maximum transaction base revision ARG
`, true
	case "rmtxns":
		return `rmtxns: usage: gosvnadmin rmtxns REPOS_PATH TXN_NAME...

Delete the named uncommitted transaction(s).

Valid options:
  -q [--quiet]             : no progress (only errors to stderr)
`, true
	case "hotcopy":
		return `hotcopy: usage: gosvnadmin hotcopy REPOS_PATH NEW_REPOS_PATH

Make a live hot copy of a repository (including db/, format, conf/, hooks/, locks/, and README.txt).

Valid options:
  --incremental            : update an existing hotcopy destination incrementally
  -q [--quiet]             : no progress (only errors to stderr)
`, true
	case "dump":
		return `dump: usage: gosvnadmin dump REPOS_PATH [-r LOWER[:UPPER] [--incremental]]

Dump the contents of filesystem to stdout in portable dumpfile format,
sending progress feedback to stderr.

Valid options:
  -r [--revision] ARG      : specify revision number ARG (or X:Y range)
  --incremental            : dump first revision incrementally
  --deltas                 : use svndiff deltas in dump output (format v3)
  -q [--quiet]             : no progress (only errors to stderr)
  -M [--memory-cache-size] ARG : size of the FSFS read cache in MiB (default: 16)
  -F [--file] ARG          : write dump stream to file ARG instead of stdout
`, true
	case "load":
		return `load: usage: gosvnadmin load REPOS_PATH

Read a dumpfile-formatted stream from stdin, committing new revisions
into the repository's filesystem.

Valid options:
  -q [--quiet]                 : no progress (only errors to stderr)
  -r [--revision] ARG          : load only revisions within ARG (or X:Y range)
  --ignore-uuid                : ignore any repository UUID found in the stream
  --force-uuid                 : set repository UUID to that found in stream, if any
  --ignore-dates               : ignore revision datestamps found in the stream
  --use-pre-commit-hook        : call pre-commit hook before committing revisions
  --use-post-commit-hook       : call post-commit hook after committing revisions
  --parent-dir ARG             : load into existing directory ARG in repository
  -M [--memory-cache-size] ARG : size of the FSFS read cache in MiB (default: 16)
  -F [--file] ARG              : read dump stream from file ARG instead of stdin
`, true
	case "setuuid":
		return `setuuid: usage: gosvnadmin setuuid REPOS_PATH [NEW_UUID]

Reset the repository UUID for REPOS_PATH. If NEW_UUID is omitted,
generate a brand new RFC 4122 v4 UUID.
`, true
	case "lslocks":
		return `lslocks: usage: gosvnadmin lslocks REPOS_PATH [PATH-IN-REPOS]

Print descriptions of all locks on or under PATH-IN-REPOS (default "/").
`, true
	case "rmlocks":
		return `rmlocks: usage: gosvnadmin rmlocks REPOS_PATH LOCKED_PATH...

Unconditionally remove lock from each LOCKED_PATH without running unlock hooks.

Valid options:
  -q [--quiet]             : no progress (only errors to stderr)
`, true
	case "setrevprop":
		return `setrevprop: usage: 1. gosvnadmin setrevprop REPOS_PATH -r REVISION NAME FILE
                   2. gosvnadmin setrevprop REPOS_PATH -t TXN NAME FILE

Set property NAME on revision REVISION or uncommitted transaction TXN
to the contents of FILE.

Valid options:
  -r [--revision] ARG           : specify revision number ARG
  -t [--transaction] ARG        : specify transaction name ARG
  --use-pre-revprop-change-hook : call pre-revprop-change hook
  --use-post-revprop-change-hook: call post-revprop-change hook
`, true
	case "delrevprop":
		return `delrevprop: usage: 1. gosvnadmin delrevprop REPOS_PATH -r REVISION NAME
                   2. gosvnadmin delrevprop REPOS_PATH -t TXN NAME

Delete property NAME on revision REVISION or uncommitted transaction TXN.

Valid options:
  -r [--revision] ARG           : specify revision number ARG
  -t [--transaction] ARG        : specify transaction name ARG
  --use-pre-revprop-change-hook : call pre-revprop-change hook
  --use-post-revprop-change-hook: call post-revprop-change hook
`, true
	case "info":
		return `info: usage: gosvnadmin info REPOS_PATH

Print metadata and storage format details about the repository at REPOS_PATH.
`, true
	default:
		return "", false
	}
}
