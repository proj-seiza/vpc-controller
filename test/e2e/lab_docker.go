//go:build containerlab

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// This file implements an alternative lab backend that reproduces the
// containerlab topology with plain docker networks. It exists because
// `containerlab deploy` needs CAP_NET_ADMIN on the host, while a docker
// network plus privileged containers only needs access to the docker API.
//
// Topology, identical to test/lab/lab.clab.yml:
//
//	vpc-mgmt     eth0 on every node (management, mirrors containerlab)
//	vpc-underlay eth1 on leaf1/leaf2     10.255.0.0/24, MTU 1550 for VXLAN
//	vpc-c1       eth2 on leaf1 / eth1 on client1
//	vpc-c2       eth2 on leaf2 / eth1 on client2
const (
	defaultFRRImage  = "quay.io/frrouting/frr:10.0.1"
	defaultHostImage = "alpine:3.20"

	// frrBootstrap writes the three files the FRR image needs (the containerlab
	// frr kind normally generates them) and then starts the daemons.
	frrBootstrap = `printf 'zebra=yes\nbgpd=yes\nisisd=yes\n' > /etc/frr/daemons && ` +
		`printf 'service integrated-vtysh-config\n' > /etc/frr/vtysh.conf && ` +
		`: > /etc/frr/frr.conf && chown -R frr:frr /etc/frr && exec /usr/lib/frr/docker-start`
)

// Note the .2 addresses: docker reserves the first address of every user
// defined network for the bridge interface on the host, so .1 is never usable
// inside a container.
type dockerNode struct {
	name       string
	mgmtIP     string
	underlayIP string
	trunkNet   string
	trunkIP    string
}

var dockerLeaves = []dockerNode{
	{name: "leaf1", mgmtIP: "10.255.255.11", underlayIP: "10.255.0.2", trunkNet: "vpc-c1", trunkIP: "10.255.1.2"},
	{name: "leaf2", mgmtIP: "10.255.255.12", underlayIP: "10.255.0.3", trunkNet: "vpc-c2", trunkIP: "10.255.2.2"},
}

// dockerEdge is the router outside the fabric that leaf1 peers with.
var dockerEdge = struct {
	name   string
	mgmtIP string
	extIP  string
}{name: "edge", mgmtIP: "10.255.255.31", extIP: "198.51.100.2"}

var dockerClients = []struct {
	name    string
	mgmtIP  string
	network string
	ip      string
}{
	{name: "client1", mgmtIP: "10.255.255.21", network: "vpc-c1", ip: "10.255.1.10"},
	{name: "client2", mgmtIP: "10.255.255.22", network: "vpc-c2", ip: "10.255.2.10"},
}

func dockerRun(args ...string) error {
	cmd := append([]string(nil), args...)
	out, err := shRaw("docker", cmd...)
	if err != nil {
		return fmt.Errorf("docker %s: %w: %s", strings.Join(cmd, " "), err, out)
	}
	return nil
}

func deployDocker() error {
	frrImage := envOr("VPC_LAB_FRR_IMAGE", defaultFRRImage)
	hostImage := envOr("VPC_LAB_HOST_IMAGE", defaultHostImage)

	// Make the deploy idempotent: drop anything left over from a failed run.
	destroyDocker()

	// The management network keeps eth0 busy so that the tenant interfaces get
	// the same names as in the containerlab lab (eth1 uplink, eth2 access).
	networks := []struct{ name, subnet, mtu string }{
		{"vpc-mgmt", "10.255.255.0/24", ""},
		{"vpc-underlay", "10.255.0.0/24", "1550"},
		{"vpc-c1", "10.255.1.0/24", ""},
		{"vpc-c2", "10.255.2.0/24", ""},
		{"vpc-ext", "198.51.100.0/24", ""},
	}
	for _, n := range networks {
		args := []string{"network", "create", "--driver", "bridge", "--subnet", n.subnet}
		if n.mtu != "" {
			args = append(args, "--opt", "com.docker.network.driver.mtu="+n.mtu)
		}
		args = append(args, n.name)
		if err := dockerRun(args...); err != nil {
			return err
		}
	}

	for _, leaf := range dockerLeaves {
		if err := dockerRun("run", "-d", "--name", container(leaf.name), "--privileged",
			"--network", "vpc-mgmt", "--ip", leaf.mgmtIP,
			"--entrypoint", "/bin/bash", frrImage, "-c", frrBootstrap); err != nil {
			return err
		}
		// eth1: the IS-IS uplink towards the other leaf.
		if err := dockerRun("network", "connect", "--ip", leaf.underlayIP, "vpc-underlay", container(leaf.name)); err != nil {
			return err
		}
		// eth2: the tenant trunk towards the host.
		if err := dockerRun("network", "connect", "--ip", leaf.trunkIP, leaf.trunkNet, container(leaf.name)); err != nil {
			return err
		}
	}

	// Extra interface on leaf1 towards the external router (eth3).
	if err := dockerRun("network", "connect", "--ip", "198.51.100.3", "vpc-ext", container("leaf1")); err != nil {
		return err
	}

	// The external router: management plus the peering link.
	if err := dockerRun("run", "-d", "--name", container(dockerEdge.name), "--privileged",
		"--network", "vpc-mgmt", "--ip", dockerEdge.mgmtIP,
		"--entrypoint", "/bin/bash", frrImage, "-c", frrBootstrap); err != nil {
		return err
	}
	if err := dockerRun("network", "connect", "--ip", dockerEdge.extIP, "vpc-ext", container(dockerEdge.name)); err != nil {
		return err
	}

	for _, c := range dockerClients {
		if err := dockerRun("run", "-d", "--name", container(c.name), "--privileged",
			"--network", "vpc-mgmt", "--ip", c.mgmtIP,
			hostImage, "sleep", "1000000"); err != nil {
			return err
		}
		if err := dockerRun("network", "connect", "--ip", c.ip, c.network, container(c.name)); err != nil {
			return err
		}
	}

	return waitForFRR()
}

func destroyDocker() error {
	names := []string{"leaf1", "leaf2", "client1", "client2", "edge"}
	for _, n := range names {
		_ = dockerRun("rm", "-f", container(n))
	}
	for _, n := range []string{"vpc-mgmt", "vpc-underlay", "vpc-c1", "vpc-c2", "vpc-ext"} {
		_ = dockerRun("network", "rm", n)
	}
	return nil
}

// waitForFRR blocks until vtysh answers inside both leaves.
func waitForFRR() error {
	deadline := time.Now().Add(90 * time.Second)
	for _, leaf := range []string{"leaf1", "leaf2", "edge"} {
		for {
			out, err := shRaw("docker", "exec", container(leaf), "vtysh", "-c", "show version")
			if err == nil && strings.Contains(out, "FRRouting") {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("vtysh did not come up on %s: %s", leaf, out)
			}
			time.Sleep(2 * time.Second)
		}
	}
	return nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// shRaw runs a command and returns its combined output. It is the primitive the
// docker backend is built on; the test helpers in e2e_test.go use testing.T.
func shRaw(command string, args ...string) (string, error) {
	cmd := exec.Command(command, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
