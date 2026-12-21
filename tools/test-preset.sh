#!/bin/sh
set -eu

root=$(CDPATH='' cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# Source the production functions without executing the KernelSU installation.
sed -n '/^[a-z_]*() {$/,/^}$/p' "$root/module/customize.sh" > "$work/functions.sh"
. "$work/functions.sh"
cd "$work"

pin1='sha256//L57ykVZd6LeaooxArB3YjdCZ6pVhGY0O19g5d7JHRSA='
pin2='sha256//A57ykVZd6LeaooxArB3YjdCZ6pVhGY0O19g5d7JHRSA='
# Any base64 digit whose low two bits are zero can end a 32-byte digest.
pin3='sha256//L57ykVZd6LeaooxArB3YjdCZ6pVhGY0O19g5d7JHR8E='
cat > base <<'EOF'
server = "wss://[::1]:8443/ws"
token = "test"
EOF
cat > keep <<'EOF'
# User settings
hb_initial = 300
[extra]
server_pin = "untouched table value"
EOF
printf 'server="wss://old.example/ws"\n  token = "old"\n' > config
cat keep >> config

check_merge() {
    cp base preset
    if [ -n "$1" ]; then printf 'server_pin = "%s"\n' "$1" >> preset; fi
    cat preset keep > expected
    apply_preset preset config
    cmp expected config
    [ "$(stat -c '%a' config)" = 600 ]
}

check_merge "$pin1"
check_merge "$pin2"
check_merge "$pin3"
cp config original
reject() {
    if apply_preset preset config; then
        echo "invalid preset accepted" >&2
        exit 1
    fi
    cmp original config
}
for bad in " server_pin = \"$pin1\"" 'server_pin = ""' 'server_pin = "sha256//short="' \
    "server_pin = \"${pin1%?}X\"" "server_pin = \"${pin1%??}B=\""; do
    cp base preset
    printf '%s\n' "$bad" >> preset
    reject
done
cp base preset
printf 'server_pin = "%s"\n server_pin="bad"\n' "$pin1" >> preset
reject
sed 's/wss:/ws:/' base > preset
reject
check_merge ''
echo "apply_preset tests passed"

# The heartbeat defaults that installs up to 0.16.3 wrote go away; a user's own values stay.
old_config() {
    printf 'server = "wss://a.example/ws"\nhb_initial = 240\nhb_min = 60\nhb_step = 120\n'
    printf 'hb_max_mobile = 1680\nhb_max_wifi = %s\nlog_level = "info"\n' "$1"
}
old_config 3600 > config
drop_old_defaults config
printf 'server = "wss://a.example/ws"\nlog_level = "info"\n' | cmp - config
[ "$(stat -c '%a' config)" = 600 ]
for own in 2400 36000; do
    old_config "$own" > config
    drop_old_defaults config
    old_config "$own" | cmp - config
done
cp "$root/module/config.example.toml" config
drop_old_defaults config
cmp "$root/module/config.example.toml" config
echo "drop_old_defaults tests passed"
