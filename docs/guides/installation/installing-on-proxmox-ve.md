---
title: Installing on Proxmox VE
order: 4
description: One VM for the control plane, GPU VMs added and removed as demand changes.
---

## Why two virtual machines

The control plane can run continuously in its own VM, and you add or remove GPU VMs with any number of GPUs as you wish, with no change for API clients. This gives you full flexibility on your GPU resources, yet continuous operations on the inference services and APIs.

## Overview

| | Control plane VM | Inference node VM |
|---|---|---|
| Example ID, name and address | `201`, `onprem-ai-control-plane`, `10.20.0.10` | `202`, `onprem-ai-inference-node`, `10.20.0.21` |
| vCPUs | 4 | 8 for 1-2 GPUs, 16 for 4 GPUs, 32 for 8 GPUs |
| Memory | 8 GB | 4 GB plus the models' host RAM, typically 32 GB for 1 GPU, 64 GB for 2-4 GPUs, 128 GB for 5-8 GPUs; ballooning off |
| Disk | 128 GB | 64 GB system + 500 GB or more for model weights |
| GPU | none | 1 or more, PCI passthrough |
| Runs all the time | yes | as demand needs |

- A few special models have larger CPU workloads and need more vCPUs and memory than these sizes. This is uncommon; the model's deploy profile lists its limits.
- Tested with: not yet. Written for Proxmox VE 8 and 9, NVIDIA GPUs, Ubuntu Server 24.04 LTS.
- Not covered: NVIDIA vGPU (one GPU shared between VMs; needs an NVIDIA AI Enterprise license).
- Examples: node `pve1`, bridge `vmbr0`, storage `local-lvm`, GPU at `0000:41:00`.
- Install options in detail: **Installing and updating the control plane**, **Installing, updating, moving and removing an inference node**.

## Before you start

- **Host firmware:** VT-d (Intel) or AMD-Vi / IOMMU (AMD) on ("Auto" is not always on), Above 4G decoding on, Resizable BAR off.
- **Host memory:** both VMs, plus about 8 GB for Proxmox VE. A GPU VM locks all its memory.
- **Addresses:** fixed for both VMs (static or DHCP reservation). The control plane's address must never change.
- **Network:**

  | From | To | Port |
  |---|---|---|
  | Inference node VM | Control plane VM | 443 |
  | Browsers | Control plane VM | 3443 |
  | API clients | Control plane VM | 443 |
  | Anything | Inference node VM | none |

- **Internet:** both VMs, directly or through a proxy. Behind a proxy, do the steps of the guide [Outbound proxy](../certificates-and-network/outbound-proxy.md) on both VMs before the install: the proxy for Docker, the proxy's certificate authority when it inspects TLS, and the proxy in both install commands: the variable `HTTPS_PROXY` for the control plane VM, the option `--outbound-proxy-url` for the inference node VM.

## Step 1: Prepare the host for passthrough

Once per host, as root in the host's shell.

**IOMMU on?**

```sh
dmesg | grep -e DMAR -e IOMMU -e AMD-Vi
```

- `DMAR: IOMMU enabled` or `AMD-Vi: Interrupt remapping enabled`: on.
- Nothing on an Intel host: add `intel_iommu=on` to `GRUB_CMDLINE_LINUX_DEFAULT` in `/etc/default/grub` and run `update-grub` (systemd-boot: `/etc/kernel/cmdline`, then `proxmox-boot-tool refresh`).

**VFIO modules, and keep the host's drivers off the GPU:**

```sh
printf 'vfio\nvfio_iommu_type1\nvfio_pci\n' >> /etc/modules
printf 'blacklist nouveau\nblacklist nvidia\n' > /etc/modprobe.d/blacklist-gpu.conf
update-initramfs -u -k all
reboot
```

**GPU in its own IOMMU group?**

```sh
lspci -nn | grep -i nvidia
find /sys/kernel/iommu_groups/ -type l | grep 41:00
```

- Only the GPU and its audio function in the group: good.
- Other devices in the group: use another PCIe slot.

## Step 2: Create the control plane VM

Upload the Ubuntu Server 24.04 ISO: **pve1 → local → ISO Images → Upload**.

```sh
qm create 201 --name onprem-ai-control-plane --ostype l26 \
  --cpu host --cores 4 --memory 8192 \
  --scsihw virtio-scsi-single --scsi0 local-lvm:128,iothread=1,discard=on \
  --net0 virtio,bridge=vmbr0 --agent enabled=1 \
  --ide2 local:iso/ubuntu-24.04.3-live-server-amd64.iso,media=cdrom \
  --boot 'order=scsi0;ide2' --onboot 1
```

**Ubuntu installer:**

- Network: manual, `10.20.0.10/24`
- Storage: entire disk; set the root volume to the full size
- OpenSSH server: yes
- Featured snaps: none (Docker as a snap is not supported)

**After the first boot:**

```sh
sudo apt-get update
sudo apt-get install -y qemu-guest-agent docker.io docker-compose-v2
```

## Step 3: Install the control plane

```sh
curl -fsSL https://get.onprem.ai/control-plane | sh
```

- Asks for `sudo` once.
- Open `https://10.20.0.10:3443`. The first visit creates the first administrator.
- Browser certificate warning: see **Trusting the control plane in your browser**.

## Step 4: Create the inference node VM

Clone or make a template now, if you want to. Never after step 6: a clone after step 6 copies the inference node's identity.

Example for 1 GPU (8 vCPUs, 32 GB):

```sh
qm create 202 --name onprem-ai-inference-node --ostype l26 \
  --machine q35 --bios ovmf \
  --efidisk0 local-lvm:1,efitype=4m,pre-enrolled-keys=0 \
  --cpu host --cores 8 --memory 32768 --balloon 0 \
  --scsihw virtio-scsi-single \
  --scsi0 local-lvm:64,iothread=1,discard=on \
  --scsi1 local-lvm:1000,iothread=1,discard=on,backup=0 \
  --net0 virtio,bridge=vmbr0 --agent enabled=1 \
  --hostpci0 0000:41:00,pcie=1 \
  --ide2 local:iso/ubuntu-24.04.3-live-server-amd64.iso,media=cdrom \
  --boot 'order=scsi0;ide2' --onboot 1
```

| Option | Why |
|---|---|
| `--machine q35 --bios ovmf` | PCIe and UEFI, needed for passthrough |
| `pre-enrolled-keys=0` | Secure Boot off; otherwise the NVIDIA driver needs an enrolled key |
| `--cpu host` | Lets the firmware map GPUs with 24 GB or more |
| `--balloon 0` | A GPU VM cannot give memory back |
| `--scsi1 ...,backup=0` | Disk 2, model weights; left out of backups, downloaded again when needed |
| `--hostpci0 0000:41:00,pcie=1` | The GPU with all its functions. More GPUs: `--hostpci1`, `--hostpci2`, ... |

Web interface instead: **System** q35 + OVMF, clear **Pre-Enroll keys**; **CPU** type host; **Memory** clear **Ballooning Device**; **Hardware → Add → PCI Device**, **Raw Device**, **All Functions**, **PCI-Express**.

Install Ubuntu as in step 2, with `10.20.0.21/24`. Leave disk 2 empty.

**Limits of a GPU VM:**

- No live migration, no snapshots with memory.
- Stop it with **Shutdown** (`qm shutdown 202`), never **Stop** (`qm stop`). Some GPUs then need a host power cycle.

## Step 5: GPU driver, Docker, NVIDIA Container Toolkit

On the inference node VM.

**GPU visible?**

```sh
lspci -nn | grep -i nvidia
```

**Driver:**

```sh
sudo apt-get update
sudo apt-get install -y qemu-guest-agent linux-headers-$(uname -r)
wget https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2404/x86_64/cuda-keyring_1.1-1_all.deb
sudo dpkg -i cuda-keyring_1.1-1_all.deb
sudo apt-get update
sudo apt-get install -y nvidia-open
```

- `nvidia-open`: Turing (2018) and newer. Older GPUs: `cuda-drivers`.

**Display modules off** (they can hang at shutdown and lock the GPU):

```sh
printf 'blacklist nvidia_drm\nblacklist nvidia_modeset\ninstall nvidia_drm /bin/false\ninstall nvidia_modeset /bin/false\n' \
  | sudo tee /etc/modprobe.d/nvidia-headless.conf
sudo update-initramfs -u
sudo reboot
```

**Check:** every GPU with its memory; only `nvidia` and `nvidia_uvm` loaded.

```sh
nvidia-smi
lsmod | grep nvidia
```

**Docker and the NVIDIA Container Toolkit:**

```sh
sudo apt-get install -y docker.io
curl -fsSL https://nvidia.github.io/libnvidia-container/gpgkey \
  | sudo gpg --dearmor -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg
curl -fsSL https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list \
  | sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' \
  | sudo tee /etc/apt/sources.list.d/nvidia-container-toolkit.list
sudo apt-get update
sudo apt-get install -y nvidia-container-toolkit
sudo nvidia-ctk runtime configure --runtime=docker
sudo systemctl restart docker
```

**Check:** the answer names `nvidia`.

```sh
sudo docker info --format '{{json .Runtimes}}'
```

## Step 6: Install the inference node

1. Control plane: **Servers → Add Inference Node**, copy the command.
2. Run it on the inference node VM within 15 minutes (the join token works once, for 15 minutes):

   ```sh
   curl -fsSL https://get.onprem.ai/node | sh -s -- \
     --control-plane-gateway-address 10.20.0.10 \
     --control-plane-root-certificate-sha256 <fingerprint> --join-token <token>
   ```

3. Mount disk 2 as the cached file set directory (`lsblk` names it, here `/dev/sdb`):

   ```sh
   sudo onprem-ai-node stop
   sudo mkfs.xfs -L cached-file-sets /dev/sdb
   sudo mkdir -p /var/lib/onprem-ai/inference-node/cached-file-sets
   echo 'LABEL=cached-file-sets /var/lib/onprem-ai/inference-node/cached-file-sets xfs defaults,nofail 0 2' \
     | sudo tee -a /etc/fstab
   sudo systemctl daemon-reload
   sudo mount /var/lib/onprem-ai/inference-node/cached-file-sets
   sudo chown onprem-ai:onprem-ai /var/lib/onprem-ai/inference-node/cached-file-sets
   sudo onprem-ai-node start
   ```

   The node's identity stays on disk 1, which your backup keeps. Details: **Data directories**.

## Step 7: Check

- **Servers:** the inference node is **Connected**, with every GPU.
- On the VM: `sudo onprem-ai-node doctor` names anything wrong.
- First model: **Getting Started**.

## Adding and removing GPU virtual machines

The control plane keeps running through all of these.

| Task | Steps |
|---|---|
| Add an inference node | Steps 4 to 7 with a new VM ID, a new address and a new command from **Add Inference Node**. |
| More GPUs in an existing VM | `qm shutdown`, add `--hostpci1 ...`, raise vCPUs and memory, `qm start`. **Servers** shows the new GPUs. Its models stop while the VM is down. |
| Remove an inference node for good | Move its models to other inference nodes first. Then on the VM: `sudo onprem-ai-node uninstall --remove-data`. Delete the VM. |
| Pause an inference node | `sudo onprem-ai-node stop`, then `qm shutdown`. It keeps its models and comes back with `sudo onprem-ai-node start`. |

- Models keep serving from their replicas on the other inference nodes.
- A model with all its replicas on the removed node stops serving. Deploy a replica elsewhere first: **Deploying models**.

## When a step fails

| What you see | Fix |
|---|---|
| VM start: `IOMMU not present` | IOMMU on in the firmware; `intel_iommu=on` on Intel (step 1). |
| VM start times out, or the host freezes | The host's driver holds the GPU, or the GPU shares its IOMMU group (step 1). |
| No NVIDIA device in the VM | Check **Hardware** for the PCI device. **Shutdown** and **Start** the VM; a reboot inside is not enough. |
| VM log: `NVRM: BAR0 is 0M`; `nvidia-smi`: `No devices were found` | `qm set 202 --cpu host`. Still failing: `qm set 202 --args '-fw_cfg name=opt/ovmf/X-PciMmio64Mb,string=524288'` (in MB, the safe values as for VMware: `524288` for 1 x H200, `1048576` for 2, `2097152` for 4, `4194304` for 8). |
| `nvidia-smi`: couldn't communicate with the NVIDIA driver | `mokutil --sb-state`: enabled means Secure Boot is on; turn it off in the VM firmware (**Esc** at boot). GPU older than Turing: `cuda-drivers`. |
| After a VM restart: `No devices were found`, log shows `WPR2 already up` | Power cycle the host. Check the display modules are off (step 5). Use **Shutdown**, never **Stop**. |
| Multi-GPU model stuck in Starting, log stops at `NCCL`, GPUs at 100% | The GPUs cannot send data directly to each other in this VM. Use one GPU per replica, or an inference node installed on the machine itself. |
| Two inference nodes connect and disconnect in turn | A clone made after step 6. On the clone only: `sudo onprem-ai-node remove-data --reset-identity`, then `sudo onprem-ai-node connect` with a new command from **Add Inference Node**. Never `uninstall --remove-data` on the clone: it removes the original too. |
| Install stops: Docker not running, or a snap | `sudo snap remove docker`, then `docker.io` (step 2). |
| Install stops: token expired or already used | New command from **Add Inference Node**. |
| Install stops: control plane not reachable | Open port 443 from `10.20.0.21` to `10.20.0.10` (Proxmox VE firewall, network, `ufw`). |
| Install stops: certificate does not name the address | See **Installing an inference node**, The address in the install command. |
| `doctor`: `nvidia-container-runtime-not-registered` | Repeat the toolkit block (step 5). |
| **Servers** shows no GPUs | `sudo onprem-ai-node doctor`; **Inference Node Container Detection** explains each finding. |
