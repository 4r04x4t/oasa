#!/usr/bin/env bash
# OASA installer for Linux with systemd.
#
# Installs (or upgrades) the archiver as a systemd service running as an
# unprivileged system user. It never deletes or overwrites recordings, the
# database or an existing configuration file, and the service only listens on
# a loopback address. Run ./install.sh --help for the options.
set -Eeuo pipefail

PREFIX=""
DATA_DIR=""
CONFIG_DIR=""
SERVICE_USER=""
LISTEN=""
UNIT_DATA_DIR=""
LANGUAGE=en
# The languages of internal/i18n; a test compares the two lists.
LANGUAGES="en hu cs de es fr it pl ro sk ru uk"
ENV_FILE_SRC=""
ROOT=""
BINARY=""
DRY_RUN=0
START=1
INSTALL_DEPS=0
ASSUME_YES=0
ACTION=install

SOURCE_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)

usage() {
	cat <<'EOF'
Usage: ./install.sh [options]          install or upgrade
       ./install.sh --uninstall        remove the service and binary (data is kept)

Options:
  --prefix DIR        install the binary to DIR/bin (default /usr/local)
  --data-dir DIR      data store with recordings and database (default /var/lib/oasa)
  --config-dir DIR    configuration directory (default /etc/oasa)
  --user NAME         system user the service runs as (default oasa)
  --listen ADDR       loopback address and port (default 127.0.0.1:8000)
  --language CODE     default interface language for a new configuration: en, hu,
                      cs, de, es, fr, it, pl, ro, sk, ru or uk (default en)
  --env-file FILE     install FILE as oasa.env when no configuration exists yet
  --binary FILE       install this prebuilt oasa binary instead of building
  --install-deps      install missing FFmpeg/build packages with apt, dnf or pacman
  --no-start          install, but do not enable or start the service
  --dry-run           only print what would be done
  --root DIR          install into a staging directory (no user, no systemd); for packaging and tests
  -y, --yes           do not ask for confirmation
  -h, --help          show this help

The data store and configuration are never deleted or overwritten. Upgrading
is running the installer again: options that are not given keep their installed
values, and the data store and address come from oasa.env.
EOF
}

say() { printf '==> %s\n' "$*"; }
warn() { printf 'warning: %s\n' "$*" >&2; }
die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}

# run prints a command and executes it unless this is a dry run.
run() {
	printf '    $ %s\n' "$*"
	if [[ $DRY_RUN -eq 0 ]]; then
		"$@"
	fi
}

while [[ $# -gt 0 ]]; do
	case "$1" in
	--prefix) PREFIX=${2:?}; shift ;;
	--data-dir) DATA_DIR=${2:?}; shift ;;
	--config-dir) CONFIG_DIR=${2:?}; shift ;;
	--user) SERVICE_USER=${2:?}; shift ;;
	--listen) LISTEN=${2:?}; shift ;;
	--language) LANGUAGE=${2:?}; shift ;;
	--env-file) ENV_FILE_SRC=${2:?}; shift ;;
	--binary) BINARY=${2:?}; shift ;;
	--root) ROOT=${2:?}; shift ;;
	--install-deps) INSTALL_DEPS=1 ;;
	--no-start) START=0 ;;
	--dry-run) DRY_RUN=1 ;;
	--uninstall) ACTION=uninstall ;;
	-y | --yes) ASSUME_YES=1 ;;
	-h | --help) usage; exit 0 ;;
	*) usage >&2; die "unknown option: $1" ;;
	esac
	shift
done

STAGED=0
if [[ -n $ROOT ]]; then
	[[ $ROOT == /* ]] || die "--root must be absolute"
	ROOT=${ROOT%/}
	STAGED=1
	START=0
fi
UNIT_PATH=/etc/systemd/system/oasa.service
BACKUP_SERVICE=/etc/systemd/system/oasa-backup.service
BACKUP_TIMER=/etc/systemd/system/oasa-backup.timer

# installed_value prints the last match of a pattern in the installed unit.
installed_value() { sed -n "s|^$1\$|\\1|p" "$ROOT$UNIT_PATH" | tail -n 1; }

# env_value prints the value systemd reads for a key of an environment file.
env_value() {
	local value
	value=$(sed -n "s|^[[:space:]]*$1[[:space:]]*=[[:space:]]*||p" "$2" | tail -n 1)
	value=${value%"${value##*[![:space:]]}"}
	if [[ $value == \"*\" || $value == \'*\' ]]; then
		value=${value:1:${#value}-2}
	fi
	printf '%s' "$value"
}

# Options that were not given keep their installed values: the paths and user
# of the unit, and the data store and address of the configuration, because
# those are the ones the service uses.
if [[ -r $ROOT$UNIT_PATH ]]; then
	SERVICE_USER=${SERVICE_USER:-$(installed_value 'User=\(.*\)')}
	PREFIX=${PREFIX:-$(installed_value 'ExecStart=\(/.*\)/bin/oasa')}
	CONFIG_DIR=${CONFIG_DIR:-$(installed_value 'EnvironmentFile=\(/.*\)/oasa\.env')}
	UNIT_DATA_DIR=$(installed_value 'ReadWritePaths=\(/[^[:space:]]*\)')
fi
PREFIX=${PREFIX:-/usr/local}
CONFIG_DIR=${CONFIG_DIR:-/etc/oasa}
SERVICE_USER=${SERVICE_USER:-oasa}
BIN_PATH=$PREFIX/bin/oasa
ENV_FILE=$CONFIG_DIR/oasa.env

env_source=$ROOT$ENV_FILE
[[ -e $env_source ]] || env_source=$ENV_FILE_SRC
if [[ -n $env_source && -r $env_source ]]; then
	configured=$(env_value OASA_STORAGE "$env_source")
	if [[ $ACTION != uninstall && -n $configured && -n $DATA_DIR && ${DATA_DIR%/} != "${configured%/}" ]]; then
		die "--data-dir $DATA_DIR differs from OASA_STORAGE=$configured in $env_source, which the service uses; leave the option out or change the file first"
	fi
	DATA_DIR=${configured:-$DATA_DIR}
	configured=$(env_value OASA_LISTEN "$env_source")
	if [[ $ACTION != uninstall && -n $configured ]]; then
		[[ -z $LISTEN || $LISTEN == "$configured" ]] ||
			warn "--listen $LISTEN ignored because $env_source has OASA_LISTEN=$configured"
		LISTEN=$configured
	fi
fi
DATA_DIR=${DATA_DIR:-${UNIT_DATA_DIR:-/var/lib/oasa}}
LISTEN=${LISTEN:-127.0.0.1:8000}

check_path() {
	[[ $1 == /* ]] || die "paths must be absolute: $1"
	[[ $1 != *[[:space:]]* ]] || die "paths must not contain spaces: $1"
}
check_path "$PREFIX"
check_path "$CONFIG_DIR"
if [[ $ACTION != uninstall ]]; then
	check_path "$DATA_DIR"
	# ProtectHome in the unit hides these directories from the service, even
	# when ReadWritePaths names them. A drop-in of the operator may allow them.
	for dir in "$PREFIX" "$DATA_DIR"; do
		if [[ $dir/ =~ ^/+(home|root|run/user)/ ]] && ! grep -qs '^ProtectHome=' "$ROOT$UNIT_PATH.d"/*.conf; then
			die "the service cannot use $dir: its unit hides /home, /root and /run/user (ProtectHome); choose another directory, bind-mount this one to a path such as /srv/oasa, or set ProtectHome in your own drop-in (systemctl edit oasa)"
		fi
	done
	[[ $SERVICE_USER =~ ^[a-z_][a-z0-9_-]{0,30}$ ]] || die "invalid user name: $SERVICE_USER"
fi
[[ " $LANGUAGES " == *" $LANGUAGE "* && $LANGUAGE != *" "* && -n $LANGUAGE ]] || die "--language must be one of: $LANGUAGES"
# The archiver itself refuses non-loopback addresses; check early.
LISTEN_RE='^(127\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}|localhost|\[::1\]):[0-9]{1,5}$'
[[ $LISTEN =~ $LISTEN_RE ]] ||
	die "the listen address $LISTEN must be a loopback address such as 127.0.0.1:8000 (put a reverse proxy in front for remote access)"

if [[ -n $ENV_FILE_SRC && $ACTION != uninstall ]]; then
	[[ -f $ENV_FILE_SRC && -r $ENV_FILE_SRC ]] || die "env file not found or unreadable: $ENV_FILE_SRC"
	while IFS= read -r line || [[ -n $line ]]; do
		line=${line%$'\r'}
		[[ $line =~ ^[[:space:]]*(#|$) ]] && continue
		if [[ $line =~ ^[[:space:]]*OASA_LISTEN=(.*)$ ]]; then
			val=${BASH_REMATCH[1]}
			val=${val#\"}
			val=${val%\"}
			val=${val#\'}
			val=${val%\'}
			[[ $val =~ $LISTEN_RE ]] ||
				die "OASA_LISTEN in $ENV_FILE_SRC must be a loopback address such as 127.0.0.1:8000"
		fi
	done <"$ENV_FILE_SRC"
fi

confirm() {
	[[ $ASSUME_YES -eq 1 || $DRY_RUN -eq 1 ]] && return 0
	local answer
	read -r -p "$1 [y/N] " answer
	[[ $answer == y || $answer == Y || $answer == yes ]]
}

need_root() {
	if [[ $STAGED -eq 0 && $DRY_RUN -eq 0 && $EUID -ne 0 ]]; then
		die "run as root (for example: sudo ./install.sh), or use --dry-run to preview"
	fi
}

[[ $(uname -s) == Linux ]] || die "this installer supports Linux only"

# ----------------------------------------------------------------- uninstall

if [[ $ACTION == uninstall ]]; then
	need_root
	say "Removing the OASA service and binary; recordings, database and configuration are kept"
	confirm "Continue?" || die "cancelled"
	if [[ $STAGED -eq 0 ]] && command -v systemctl >/dev/null && systemctl list-unit-files oasa.service >/dev/null 2>&1; then
		run systemctl disable --now oasa.service || true
		run systemctl disable --now oasa-backup.timer || true
	fi
	[[ -e $ROOT$UNIT_PATH ]] && run rm -f "$ROOT$UNIT_PATH"
	for added in "$BACKUP_SERVICE" "$BACKUP_TIMER"; do
		[[ -e $ROOT$added ]] && run rm -f "$ROOT$added"
	done
	[[ $STAGED -eq 0 ]] && command -v systemctl >/dev/null && run systemctl daemon-reload
	[[ -e $ROOT$BIN_PATH ]] && run rm -f "$ROOT$BIN_PATH"
	[[ -e $ROOT$BIN_PATH.previous ]] && run rm -f "$ROOT$BIN_PATH.previous"
	say "Kept: $DATA_DIR (recordings and database) and $ENV_FILE (configuration)."
	say "Delete them yourself only if you are sure; this cannot be undone."
	exit 0
fi

# ------------------------------------------------------------------- checks

say "Checking requirements"
FFMPEG=$(command -v ffmpeg || true)
FFPROBE=$(command -v ffprobe || true)
missing_media() {
	[[ -z $FFMPEG || -z $FFPROBE ]] && return 0
	local encoders
	encoders=$("$FFMPEG" -hide_banner -encoders 2>/dev/null || true)
	[[ $encoders != *libopus* || $encoders != *libmp3lame* ]]
}
need_build() { [[ -z $BINARY ]]; }
missing_build() {
	need_build || return 1
	! command -v go >/dev/null || ! command -v cc >/dev/null
}

install_packages() {
	local packages=("$@")
	if command -v apt-get >/dev/null; then
		run apt-get update
		run apt-get install -y "${packages[@]}"
	elif command -v dnf >/dev/null; then
		run dnf install -y "${packages[@]}"
	elif command -v pacman >/dev/null; then
		run pacman -S --needed --noconfirm "${packages[@]}"
	else
		die "no supported package manager (apt, dnf, pacman); install the packages yourself"
	fi
}

if missing_media || missing_build; then
	if [[ $INSTALL_DEPS -eq 1 ]]; then
		need_root
		packages=()
		missing_media && packages+=(ffmpeg)
		if missing_build; then
			if command -v apt-get >/dev/null; then packages+=(golang-go gcc); else packages+=(go gcc); fi
		fi
		say "Installing packages: ${packages[*]}"
		install_packages "${packages[@]}"
		FFMPEG=$(command -v ffmpeg || true)
		FFPROBE=$(command -v ffprobe || true)
	fi
fi
if missing_media; then
	[[ $DRY_RUN -eq 1 ]] || die "FFmpeg and ffprobe with the libopus and libmp3lame encoders are required (e.g. apt install ffmpeg), or rerun with --install-deps"
	warn "FFmpeg with libopus and libmp3lame is missing (dry run continues)"
fi

if need_build; then
	command -v go >/dev/null || die "Go 1.24 or newer is required to build (or pass --binary, or rerun with --install-deps)"
	command -v cc >/dev/null || die "a C compiler (cc) is required for the SQLite driver (e.g. apt install gcc)"
	go_version=$(go env GOVERSION 2>/dev/null || true)
	go_version=${go_version#go}
	major=${go_version%%.*}
	rest=${go_version#*.}
	minor=${rest%%[!0-9]*}
	if [[ -z $major || -z $minor ]] || ((major < 1 || (major == 1 && minor < 24))); then
		die "Go 1.24 or newer is required to build (found ${go_version:-none}); install a newer Go or pass --binary"
	fi
	[[ -f $SOURCE_DIR/go.mod && -d $SOURCE_DIR/cmd/oasa ]] || die "run the installer from the OASA source directory, or pass --binary"
fi

# -------------------------------------------------------------------- build

if need_build; then
	say "Building oasa (CGO)"
	BUILD_DIR=$SOURCE_DIR/build
	BINARY=$BUILD_DIR/oasa
	build=(env CGO_ENABLED=1 go build -trimpath -tags sqlite_fts5 -o "$BINARY" ./cmd/oasa)
	if [[ $DRY_RUN -eq 0 ]]; then
		mkdir -p "$BUILD_DIR"
		# Build as the invoking user, so no root-owned Go caches are created.
		if [[ $EUID -eq 0 && -n ${SUDO_USER:-} && $SUDO_USER != root ]]; then
			chown "$SUDO_USER" "$BUILD_DIR"
			(cd "$SOURCE_DIR" && run sudo -u "$SUDO_USER" -H "${build[@]}")
		else
			(cd "$SOURCE_DIR" && run "${build[@]}")
		fi
	else
		printf '    $ (cd %s && %s)\n' "$SOURCE_DIR" "${build[*]}"
	fi
fi
if [[ $DRY_RUN -eq 0 ]]; then
	[[ -f $BINARY && -x $BINARY ]] || die "binary not found or not executable: $BINARY"
fi

# ------------------------------------------------------------------ install

need_root
EXISTING=0
[[ -e $ROOT$BIN_PATH || -e $ROOT$UNIT_PATH ]] && EXISTING=1
if [[ $EXISTING -eq 1 ]]; then
	say "Upgrading the existing installation (data and configuration are kept)"
else
	say "Installing to $BIN_PATH, data in $DATA_DIR, configuration in $ENV_FILE"
fi
confirm "Continue?" || die "cancelled"

if [[ $STAGED -eq 0 ]] && ! id -u "$SERVICE_USER" >/dev/null 2>&1; then
	nologin=$(command -v nologin || echo /usr/sbin/nologin)
	run useradd --system --user-group --home-dir "$DATA_DIR" --no-create-home --shell "$nologin" "$SERVICE_USER"
fi

owner() {
	if [[ $STAGED -eq 0 ]]; then
		run chown "$1" "$2"
	fi
}

run install -d -m 0755 "$ROOT$PREFIX/bin"
run install -d -m 0750 "$ROOT$DATA_DIR"
owner "$SERVICE_USER:$SERVICE_USER" "$ROOT$DATA_DIR"
run install -d -m 0750 "$ROOT$CONFIG_DIR"
owner "root:$SERVICE_USER" "$ROOT$CONFIG_DIR"

# Replace the binary atomically; a running service keeps the old file open.
run install -m 0755 "$BINARY" "$ROOT$BIN_PATH.new"
# The replaced program is kept for going back to it.
if [[ -f $ROOT$BIN_PATH ]] && ! cmp -s "$ROOT$BIN_PATH" "$ROOT$BIN_PATH.new"; then
	run cp -p "$ROOT$BIN_PATH" "$ROOT$BIN_PATH.previous"
fi
run mv -f "$ROOT$BIN_PATH.new" "$ROOT$BIN_PATH"

random_text() {
	# Letters and digits only, from the kernel's random source.
	local length=$1 text=""
	while [[ ${#text} -lt $length ]]; do
		text+=$(head -c 64 /dev/urandom | base64 | tr -dc 'A-Za-z0-9')
	done
	printf '%s' "${text:0:length}"
}

CREDENTIALS=""
if [[ -e $ROOT$ENV_FILE ]]; then
	say "Keeping the existing configuration $ENV_FILE"
	if [[ -n $ENV_FILE_SRC ]]; then
		warn "--env-file ignored because $ENV_FILE already exists"
	fi
elif [[ -n $ENV_FILE_SRC ]]; then
	say "Installing the configuration $ENV_FILE from $ENV_FILE_SRC"
	run install -m 0640 "$ENV_FILE_SRC" "$ROOT$ENV_FILE.new"
	owner "root:$SERVICE_USER" "$ROOT$ENV_FILE.new"
	run mv -n "$ROOT$ENV_FILE.new" "$ROOT$ENV_FILE"
	if [[ $DRY_RUN -eq 0 ]]; then
		rm -f "$ROOT$ENV_FILE.new"
	fi
else
	say "Creating the configuration $ENV_FILE"
	admin_lines="# Administrator for a new, empty data store. Remove these two lines after the first login."
	if [[ -e $ROOT$DATA_DIR/data.db ]]; then
		admin_lines="# The data store already has a database; its existing users are kept."
	elif [[ $DRY_RUN -eq 1 ]]; then
		echo "    (a random first administrator would be generated and shown once)"
	else
		admin_id=$(random_text 16)
		admin_password=$(random_text 24)
		admin_lines+=$'\n'"OASA_ADMIN_ID=$admin_id"$'\n'"OASA_ADMIN_PASSWORD=$admin_password"
		CREDENTIALS="$admin_id $admin_password"
	fi
	config="# OASA configuration (see docs/experimental-go.md for every setting).
OASA_STORAGE=$DATA_DIR
OASA_LISTEN=$LISTEN
OASA_FFMPEG=${FFMPEG:-ffmpeg}
OASA_FFPROBE=${FFPROBE:-ffprobe}
OASA_LANGUAGE=$LANGUAGE
# Set to true when a HTTPS reverse proxy serves the interface.
OASA_SECURE_COOKIES=false
$admin_lines
"
	printf '    write %s (mode 0640)\n' "$ENV_FILE"
	if [[ $DRY_RUN -eq 0 ]]; then
		(
			umask 0137
			printf '%s' "$config" >"$ROOT$ENV_FILE.new"
		)
		owner "root:$SERVICE_USER" "$ROOT$ENV_FILE.new"
		mv -n "$ROOT$ENV_FILE.new" "$ROOT$ENV_FILE"
		rm -f "$ROOT$ENV_FILE.new"
	fi
fi

# The units are generated from the files in deploy/ with this installation's
# paths and user.
write_unit() { # template, target, command
	[[ -f $1 ]] || die "missing $1"
	local unit
	unit=$(sed -e "s|^User=.*|User=$SERVICE_USER|" -e "s|^Group=.*|Group=$SERVICE_USER|" \
		-e "s|^EnvironmentFile=.*|EnvironmentFile=$ENV_FILE|" -e "s|^ExecStart=.*|ExecStart=$3|" \
		-e "s|^ReadWritePaths=.*|ReadWritePaths=$DATA_DIR|" "$1")
	printf '    write %s\n' "$2"
	if [[ $DRY_RUN -eq 0 ]]; then
		install -d -m 0755 "$ROOT$(dirname "$2")"
		printf '%s\n' "$unit" >"$ROOT$2.new"
		chmod 0644 "$ROOT$2.new"
		mv -f "$ROOT$2.new" "$ROOT$2"
	fi
}
write_unit "$SOURCE_DIR/deploy/oasa.service" "$UNIT_PATH" "$BIN_PATH"
write_unit "$SOURCE_DIR/deploy/oasa-backup.service" "$BACKUP_SERVICE" "$BIN_PATH backup $DATA_DIR/local-backups"
write_unit "$SOURCE_DIR/deploy/oasa-backup.timer" "$BACKUP_TIMER" ""

if [[ $STAGED -eq 0 ]]; then
	command -v systemctl >/dev/null || die "systemd is required to run the service"
	run systemctl daemon-reload
	# The database is copied before the new program changes it.
	if [[ $EXISTING -eq 1 && -f $DATA_DIR/data.db ]]; then
		say "Backing up the database to $DATA_DIR/local-backups"
		run systemctl start oasa-backup.service ||
			die "the database backup failed (journalctl -u oasa-backup.service); the service was not restarted, and the program before this one is $BIN_PATH.previous"
	fi
	if [[ $START -eq 1 ]]; then
		run systemctl enable --now oasa-backup.timer
		if [[ $EXISTING -eq 1 ]] && systemctl is-active --quiet oasa.service; then
			run systemctl restart oasa.service
		else
			run systemctl enable --now oasa.service
		fi
	fi
fi

# ------------------------------------------------------------------ verify

if [[ $START -eq 1 && $DRY_RUN -eq 0 ]]; then
	say "Waiting for the service to answer on http://$LISTEN/"
	ready=0
	for _ in $(seq 1 60); do
		if command -v curl >/dev/null && curl -fsS -o /dev/null "http://$LISTEN/"; then
			ready=1
			break
		fi
		sleep 1
	done
	if [[ $ready -eq 1 ]]; then
		say "OASA is running."
	else
		warn "the service did not answer within 60 seconds; check: journalctl -u oasa.service"
		[[ -f $BIN_PATH.previous ]] &&
			warn "to go back: install -m 0755 $BIN_PATH.previous $BIN_PATH && systemctl restart oasa.service"
	fi
fi

echo
say "Done."
echo "    Interface:     http://$LISTEN/  (loopback only; from another computer use an SSH tunnel,"
echo "                   e.g. ssh -L 8000:$LISTEN server, or a HTTPS reverse proxy)"
echo "    Data:          $DATA_DIR"
echo "    Configuration: $ENV_FILE"
echo "    Reverse proxy: see docs/experimental-go.md (HTTPS reverse proxy / Caddy) for remote access and webhooks"
echo "    Logs:          journalctl -u oasa.service"
echo "    Backups:       $DATA_DIR/local-backups, daily (oasa-backup.timer)"
if [[ -n $CREDENTIALS ]]; then
	read -r admin_id admin_password <<<"$CREDENTIALS"
	echo
	echo "    First administrator (shown once; also in $ENV_FILE):"
	echo "      identifier: $admin_id"
	echo "      password:   $admin_password"
	echo "    After the first login, change the password in the interface and delete the"
	echo "    OASA_ADMIN_ID and OASA_ADMIN_PASSWORD lines from $ENV_FILE."
fi
if [[ $STAGED -eq 1 ]]; then
	echo "    (Staged under $ROOT: no user, ownership or systemd changes were made.)"
elif [[ $START -eq 0 ]]; then
	echo "    Start it with: systemctl enable --now oasa.service"
fi
