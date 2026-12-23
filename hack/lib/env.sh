# Settings of the installation the scripts in hack/ run against. Sourced by
# them:
#
#   . "$(dirname "$0")/lib/env.sh"
#   need CONTEXT "kubectl context of the cluster"
#
# A value comes from the environment or, when it is not set there, from
# hack/local.env (NAME=value lines, taken literally; git ignores the file).
# hack/local.env.example lists the names. There are no defaults, so that no
# script reaches a cluster or a mail server by accident.
_env_file="$(dirname "$0")/local.env"
if [ -f "$_env_file" ]; then
	while IFS='=' read -r _name _value || [ -n "$_name" ]; do
		case $_name in '' | \#*) continue ;; *[!A-Za-z0-9_]*)
			echo "$_env_file: not a NAME=value line: $_name" >&2
			exit 64
			;;
		esac
		eval "_set=\${$_name:-}"
		[ -n "$_set" ] || export "$_name=$_value"
	done <"$_env_file"
fi

need() { # NAME description
	eval "_set=\${$1:-}"
	[ -n "$_set" ] && return 0
	echo "$(basename "$0"): set $1 ($2) in the environment or in hack/local.env" >&2
	exit 64
}
