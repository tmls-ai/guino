# Guino on a server with live services

Agents work as root, run anything from the internet and use all the CPU they get. On a server that also runs live services, put Docker, Guino and all sandboxes into one virtual machine. `scripts/walled-machine.sh` makes it, with the QEMU of your distribution and one systemd unit. It does not touch the Docker, the networks or the existing firewall rules of the server. It adds the units `guino-machine` and `guino-machine-wall`, which start with the server, a system user of the same name, the kernel modules `vhost_vsock` and `vsock_diag`, and an nftables table `guino_machine` that matches only the traffic of that user.

You need an x86_64 server with KVM, systemd on cgroup v2, and a Guino binary with [kept sandboxes](../api-reference.md#kept-sandboxes).

```bash
sudo apt-get install qemu-system-x86 qemu-utils socat nftables
sudo ./scripts/walled-machine.sh install ./bin/guino
sudo /var/lib/guino-machine/machine ssh
```

A folder after the binary is used instead of `/var/lib/guino-machine`.

On Ubuntu, installing a package can restart services of the server. To prevent that, put `NEEDRESTART_SUSPEND=1` before `apt-get`.

## What it can reach

The machine reaches the internet over IPv4, and nothing of the server: no address of the server, not its loopback, no container, no private network, no metadata address. systemd enforces this on the unit of the machine (`IPAddressDeny`). Before each start a probe behind the same filter tries to reach the server. If it can, the machine does not start.

The way in is a virtual socket, so no port is open. Only root on the server holds the key.

Things to know:

- The addresses of the server are read before each start. A second unit, `guino-machine-wall`, adds an address as soon as the server gets it.
- An address that is not on a network interface of the server is not found, for example the public address of a cloud server behind NAT. Name it in `DENY`.
- To others on the internet the machine has the address of the server. A database or partner API that lets this address in also lets the agents in: name it in `DENY`.
- A program on the server that listens on a virtual socket could be reached. The machine does not start beside one; do not start one later.

## Settings

Give them to the first install, after `sudo`:

```bash
sudo CPUS=8 MEMORY_GB=16 DISK_GB=100 ./scripts/walled-machine.sh install ./bin/guino
```

Later installs keep them, and a change applies after `systemctl restart guino-machine`, which ends what runs inside.

| Setting | Default | Description |
|---------|---------|-------------|
| `CPUS` | `4` | Cores it can use. Services of the server come first when both want them |
| `MEMORY_GB` | `8` | Memory of the machine, taken from the server as it is used |
| `DISK_GB` | `60` | Reserved in full at the first install, and not changed later |
| `KEEP_FREE_GB` | `50` | The install refuses when less would stay free on the server |
| `WRITE_MBPS`, `WRITE_IOPS` | `50`, `500` | Most it writes per second |
| `READ_MBPS`, `READ_IOPS` | `100`, `1000` | Most it reads per second |
| `UPLOAD_MBPS` | `20` | Most it sends per second, in megabytes. What it receives is not limited |
| `DENY` | | More IPv4 addresses or ranges it must not reach, separated by spaces. One you take out stays denied until the server restarts |
| `CID` | `42` | Number of its virtual socket, different for each machine on a server |

The machine opens at most 200 new connections per second. Its connections share one table with those of the server, and a port scan from inside could otherwise fill it, so that live services get no new ones.

The limits for the disk decide how long a live database waits for its own writes. Without them, single writes of a service beside three busy sandboxes took more than 300 ms in our tests. Measure on your server, and use a disk of its own for the machine when no limit is low enough.

Inside, all sandboxes together get 80 % of the memory, and each one half of it unless its create request says otherwise. Each can use all the CPUs. A machine installed before sandboxes had a default CPU limit needs `default_cpu: 0` under `sandbox` in its `/etc/guino/config.yaml` for that.

When the server shuts down, it waits up to two minutes for the machine.

## Update

Run `install` again with the new binary. The disk stays. Guino restarts, and [kept sandboxes](../api-reference.md#kept-sandboxes) go on running meanwhile. All others are destroyed, as at each stop of Guino. When the new version does not start, the one before comes back with its data.

Do not go back to a version without kept sandboxes: it destroys them.

## Remove

This deletes all sandboxes and their files:

```bash
sudo systemctl disable --now guino-machine guino-machine-wall
sudo rm -r /etc/systemd/system/guino-machine.service /etc/systemd/system/guino-machine-wall.service /var/lib/guino-machine
sudo systemctl daemon-reload
sudo nft delete table inet guino_machine
sudo userdel guino-machine
```
