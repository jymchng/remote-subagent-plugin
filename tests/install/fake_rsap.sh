#!/usr/bin/env bash
# Fake rsap binary for tests/install_test.sh: records its argv and fakes mesh state.
# RELEASE_MARK is substituted when the test builds the release.
echo "$*" >> "${FAKE_LOG:?}"
: "RELEASE_MARK"
case "$1 ${2:-}" in
  "mesh init") mkdir -p "$RSAP_HOME/pki"; : > "$RSAP_HOME/pki/machine.crt"; : > "$RSAP_HOME/pki/ca.key" ;;
  "mesh join") mkdir -p "$RSAP_HOME/pki"; : > "$RSAP_HOME/pki/machine.crt" ;;
  "mesh token") echo "rsap1.FAKETOKEN" ;;
  "mesh ls") echo "NAME ADDRESS" ;;
esac
[ -z "${FAKE_FAIL:-}" ] || [ "$1 ${2:-}" != "$FAKE_FAIL" ] || exit 7
exit 0
