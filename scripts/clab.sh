#!/bin/sh
# Run the real containerlab inside a privileged container.
#
# containerlab needs CAP_NET_ADMIN on the host to create the veth pairs between
# nodes. When the caller cannot use sudo (for example because the session runs
# with no_new_privs), driving containerlab from a privileged container that
# shares the host network namespace and the docker socket is equivalent: the
# veth pairs are created in the host namespace and the nodes are started by the
# host docker daemon.
#
# Usage:
#   scripts/clab.sh deploy -t test/lab/lab.clab.yml
#   scripts/clab.sh inspect -t test/lab/lab.clab.yml
#   scripts/clab.sh destroy -t test/lab/lab.clab.yml --cleanup
#
# The repository is mounted at the same absolute path inside the container so
# that bind mounts containerlab passes to the docker daemon resolve correctly
# on the host.
set -e

repo=$(cd "$(dirname "$0")/.." && pwd)

if [ ! -x "$repo/bin/containerlab" ]; then
	echo "scripts/clab.sh: bin/containerlab is missing; download it with:" >&2
	echo "  make clab-bin" >&2
	exit 1
fi

exec docker run --rm --privileged --network host --pid host \
	-v /var/run/docker.sock:/var/run/docker.sock \
	-v "$repo:$repo" \
	-w "$repo" \
	alpine:3.20 \
	./bin/containerlab "$@"
