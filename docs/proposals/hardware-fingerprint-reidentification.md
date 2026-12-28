# Recognizing a machine after a Windows reinstall

The [matching and adoption rules](../architecture/hardware-detection.md#recognizing-a-reinstalled-machine)
are implemented. The remaining platform question is how a Windows
collector supplies comparable signals. See the [Windows checklist](flagged-gaps.md)
for packaging, permissions and service requirements.

Collect the SMBIOS product UUID and board and chassis serials through
WMI, `MachineGuid` from the registry, physical adapter addresses, disk
serials through `IOCTL_STORAGE_QUERY_PROPERTY` and NVML GPU UUIDs.
Determine which signals a service account can obtain on physical hosts
and in VMs, including access to the public TPM endorsement key.

Verify an OS switch in both directions on the same machine. Equivalent
firmware UUID spellings must match, a missing signal must allow lower
tiers to be evaluated, and clones must never be silently merged.
