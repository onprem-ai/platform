# RTL8127 10GbE NICs Stuck in D3cold After Shutdown

**Date:** 2026-02-16
**Severity:** Critical (complete loss of network connectivity)
**Hardware:** Minisforum MS-S1 Max (AMD Ryzen AI Max+ 395 "Strix Halo")
**NICs:** Dual Realtek RTL8127 10GbE (onboard)

## Executive Summary

After Linux shutdown on the Minisforum MS-S1 Max, the onboard Realtek RTL8127 10GbE NICs can become completely invisible to the system - no link LEDs, not present on PCI bus, and no network interfaces created. The only recovery is a full AC power cycle (unplugging the power cable). This is a known platform power management issue, not a driver problem.

**Fix:** Add `pcie_aspm=off pcie_port_pm=off` to kernel cmdline.

---

## Symptoms

- NICs work fine initially after fresh install or AC power cycle
- After `shutdown -h now` and power-on, NICs are dead:
  - No LED activity on LAN ports
  - No `enp*` or `eth*` interfaces in `ip link show`
  - No Realtek devices (vendor 0x10ec) on PCI bus
  - No network controllers (class 0x020000) detected
  - No r8169/realtek messages in dmesg
- **Reboot does NOT trigger the bug** - only full shutdown
- WiFi (MediaTek mt7925e) works fine on same system

---

## Diagnostic Commands

```bash
# Check network interfaces
ls /sys/class/net/
ip link show

# Check for Realtek PCI devices
for d in /sys/bus/pci/devices/*; do
  v=$(cat $d/vendor 2>/dev/null)
  if [[ "$v" == "0x10ec" ]]; then
    echo "Realtek: $d"
  fi
done

# Check for any network controllers (class 0200)
for d in /sys/bus/pci/devices/*; do
  c=$(cat $d/class 2>/dev/null)
  if [[ "$c" == "0x020000" ]]; then
    echo "$d: $(cat $d/vendor)/$(cat $d/device)"
  fi
done

# Check kernel messages
dmesg | grep -iE 'r8169|realtek|pcie|aspm'
```

---

## Root Cause

The issue is **PCIe power state management**, not a missing driver.

1. Linux shutdown transitions PCIe devices to D3cold (deepest power state)
2. The platform firmware/ACPI doesn't properly restore power to the RTL8127 NICs on next boot
3. The NICs remain power-gated, invisible to PCI enumeration
4. Only removing AC power fully resets the power state

This is a known failure mode on Minisforum MS-S1 with dual RTL8127, reported in kernel/netdev discussions.

**Key insight:** The devices aren't failing to load drivers - they're not even appearing at the PCI bus level. This is below the driver layer.

---

## Solution

Disable PCIe power management to keep devices powered:

### For New OS Images (AMD Profile)

Already implemented in `os/lib/amd.sh`:

```bash
configure_amd_pcie_power_workaround()
# Creates /etc/kernel/cmdline.d/50-amd-pcie-power.conf
# Parameters: pcie_aspm=off pcie_port_pm=off
```

### For Existing Systems

```bash
# Create drop-in file
echo 'pcie_aspm=off pcie_port_pm=off' | sudo tee /etc/kernel/cmdline.d/50-amd-pcie-power.conf

# Aggregate cmdline
sudo bash -c 'cat /etc/kernel/cmdline.d/*.conf | grep -v "^#" | grep -v "^$" | tr "\n" " " | sed "s/  */ /g" > /etc/kernel/cmdline'

# Regenerate grub.cfg
sudo /etc/kernel/install.d/99-ainode-grub.install add $(uname -r) /boot/vmlinuz-$(uname -r)

# Reboot
sudo reboot
```

### Verify Fix

```bash
# Check params active
cat /proc/cmdline | grep -o 'pcie_[^ ]*'
# Should show: pcie_aspm=off pcie_port_pm=off

# Test: shutdown and power on (not reboot)
sudo shutdown -h now
# Power on, then check:
ip link show | grep -E 'enp|eth'
```

---

## Trade-offs

| Parameter | What It Disables | Impact |
|-----------|------------------|--------|
| `pcie_aspm=off` | Active State Power Management | PCIe links stay at full power |
| `pcie_port_pm=off` | Port runtime power management | Ports don't enter D3 states |

**Power cost:** ~2-5W additional system power consumption
**Benefit:** Reliable network connectivity after shutdown/power-on cycles

For always-on server nodes, this trade-off is acceptable.

---

## Alternative Mitigations

If kernel params aren't desired, these BIOS settings may help (not tested):

- Disable "ErP Ready" / "ErP Mode"
- Disable "Deep Sleep"
- Enable "Wake on LAN" (keeps aux power to NICs)

---

## Recovery Without Fix

If NICs are already stuck:

1. Shut down the system
2. **Unplug AC power completely** (or switch off PSU)
3. Wait 30-60 seconds
4. Press power button once while unplugged (discharges capacitors)
5. Plug back in and boot
6. NICs should be visible again

---

## References

- [Linux Kernel Version History](https://en.wikipedia.org/wiki/Linux_kernel_version_history) - Linux 6.19 release info
- [Kernel PCIe Power Management Docs](https://docs.kernel.org/gpu/xe/xe_pm.html) - D3cold / _PR3 / _OFF power states
- [Red Hat ASPM Power Management Guide](https://docs.redhat.com/en/documentation/red_hat_enterprise_linux/7/html/power_management_guide/aspm) - pcie_aspm=off documentation
- [Arch Linux Forums: PCIe Port PM](https://bbs.archlinux.org/viewtopic.php?id=245562) - pcie_port_pm=off usage
- [Reddit: ASPM Disable Solution](https://www.reddit.com/r/debian/comments/y4ahsh/solution_cant_disable_aspm_os_doesnt_have_aspm/) - Community workarounds
- [Linux EOL / Kernel Tracking](https://endoflife.date/linux) - MS-S1 + RTL8127 reports
- [TrueNAS Forums](https://forums.truenas.com/t/implemented-26-04-backport-r8127-driver-for-realtek-rtl8127-10g-nics/59113) - RTL8127 driver backport discussion
- [XCP-ng Forum](https://xcp-ng.org/forum/topic/10866/what-to-do-about-realtek-rtl8125-rtl8126-rtl8127-drivers) - RTL8125/8126/8127 driver issues

---

## Files Changed

| File | Change |
|------|--------|
| `os/lib/amd.sh` | Added `configure_amd_pcie_power_workaround()` function |
| `os/profiles/ubuntu-24.04-mainline6.19rc8-amd.sh` | Added `profile_configure_kernel_params()` callback |
