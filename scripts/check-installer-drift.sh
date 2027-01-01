#!/usr/bin/env bash
# Check the installers in the current directory against locally available tags.
set -eu
export LC_ALL=C

if [ "$(git rev-parse --is-inside-work-tree 2>/dev/null)" != true ]; then
	printf '%s\n' 'not a git checkout'
	exit 2
fi
if ! tags="$(git tag --list)"; then
	printf '%s\n' 'could not list local tags'
	exit 2
fi

printf '%s\n' "$tags" | awk '
	# Compare decimal components as strings of equal length to avoid rounding.
	function older(left, right,    a, b, i) {
		split(left, a, "[.]")
		split(right, b, "[.]")
		for (i = 1; i <= 3; i++) {
			sub(/^0+/, "", a[i])
			sub(/^0+/, "", b[i])
			if (length(a[i]) != length(b[i]))
				return length(a[i]) < length(b[i])
			if (("x" a[i]) != ("x" b[i]))
				return ("x" a[i]) < ("x" b[i])
		}
		return 0
	}

	function check(file,    line, result, count, version) {
		while ((result = (getline line < file)) > 0) {
			if (sub(/^[[:blank:]]*((export|readonly)[[:blank:]]+)?VERSION=/, "", line)) {
				count++
				if (line ~ /^"\$\{VERSION:-[0-9]+\.[0-9]+\.[0-9]+\}"([[:blank:]]+#.*)?[[:blank:]]*$/) {
					sub(/^"\$\{VERSION:-/, "", line)
					sub(/\}".*$/, "", line)
					version = line
				}
			}
		}
		close(file)
		if (result < 0)
			return "missing or unreadable installer script"
		if (count > 1)
			return "more than one VERSION assignment"
		if (version == "")
			return "no readable VERSION default"
		if (older(version, substr(newest, 2))) {
			printf "STALE %s: default %s is older than newest release tag %s\n", file, version, newest
			stale = 1
		}
		return ""
	}

	/^v[0-9]+\.[0-9]+\.[0-9]+$/ {
		if (newest == "" || older(substr(newest, 2), substr($0, 2)))
			newest = $0
	}

	END {
		if (newest == "") {
			print "no stable tag"
			exit 2
		}
		cli_error = check("install.sh")
		app_error = check("install-app.sh")
		if (cli_error != "")
			print "install.sh: " cli_error
		if (app_error != "")
			print "install-app.sh: " app_error
		if (cli_error != "" || app_error != "")
			exit 2
		exit stale ? 1 : 0
	}
'
