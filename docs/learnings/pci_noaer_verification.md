# pci=noaer Workaround Verification

**Created:** 2026-02-11
**Architecture:** ADR-017 Kernel Command Line Management
**Related:** `docs/learnings/260211-ssh-hang-pcie-gpu-errors.md`

## Kernel Parameter Location

Parameters are managed via drop-in files:

```
/etc/kernel/cmdline.d/
├── 00-base.conf              # Base console params
└── 50-nvidia-blackwell.conf  # pci=noaer nvidia-drm.modeset=0
```

These are aggregated into `/etc/kernel/cmdline` at build time, which is read by:
- Provisioner (fresh installs)
- kernel-install hook (kernel updates)

## Verification Steps

### 1. Confirm pci=noaer is active

```bash
cat /proc/cmdline | grep -o "pci=noaer"
```

Expected: `pci=noaer`

### 2. Check if AER messages are suppressed

```bash
sudo dmesg | grep -i -E "(aer|pcie.*error)" | wc -l
```

Expected: Should be 0 or very low (vs hundreds before)

### 3. Check for any PCIe errors in journal

```bash
sudo journalctl -k --since "5 minutes ago" | grep -i -E "(pcie|aer)"
```

Expected: No output or minimal output

### 4. Verify GPU is functional

```bash
nvidia-smi
```

Expected: GPU visible and operational

### 5. Verify cmdline source files

```bash
cat /etc/kernel/cmdline
cat /etc/kernel/cmdline.d/50-nvidia-blackwell.conf
```

### 6. Monitor for stability

Watch for any new errors over the next hour:

```bash
sudo journalctl -kf | grep -i "pcie\|aer"
```

## Success Criteria

- [ ] `pci=noaer` visible in `/proc/cmdline`
- [ ] No AER flood in dmesg
- [ ] GPU working normally
- [ ] SSH remains responsive over extended period (monitor for 24h)

## Adding New Kernel Parameters

To add new kernel parameters:

1. Create a drop-in file in `os/files/etc/kernel/cmdline.d/` (or inline in a lib script)
2. Use naming convention: `NN-description.conf` where NN determines order
3. Rebuild OS image - aggregation happens automatically
4. Parameters will be applied on fresh install or kernel update
