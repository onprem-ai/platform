package hardware

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/shirou/gopsutil/v4/disk"
)

// The machine's storage: its local disks and the filesystems on them. What
// each one is travels with the hardware inventory; how full each filesystem
// is travels with every host telemetry sample (FilesystemUsages). Both are
// Linux reads; on another platform the node reports none, an honest absence.

// diskIdentity is one local whole disk: never a partition or a logical
// volume, which carry filesystems.
type diskIdentity struct {
	Name      string  `json:"name"`
	Model     *string `json:"model"`
	Vendor    *string `json:"vendor"`
	SizeBytes *uint64 `json:"size_bytes"`
	// "nvme", "ssd", or "hdd"; nil when the node cannot tell.
	Media     *string `json:"media"`
	Removable *bool   `json:"removable"`
}

// filesystemIdentity is one local filesystem, once however many times it is
// mounted: its device names it.
type filesystemIdentity struct {
	Device           string   `json:"device"`
	Type             string   `json:"type"`
	MountPoint       string   `json:"mount_point"`
	OtherMountPoints []string `json:"other_mount_points"`
	ReadOnly         bool     `json:"read_only"`
	// The disk it lives on, by diskIdentity.Name; nil when the node cannot
	// trace it to one.
	DiskName *string `json:"disk_name"`
	// The Kubernetes volume's name when every mount point is a pod volume's;
	// nil for the machine's own filesystems.
	KubernetesVolumeName *string `json:"kubernetes_volume_name"`
}

// kubernetesVolumeName names the Kubernetes volume a filesystem is when every
// one of its mount points follows the kubelet's pod volume layout,
// ".../pods/<pod uid>/volumes/kubernetes.io~<plugin>/<volume name>[/mount]",
// wherever the kubelet's root directory is. Nil when any mount point is the
// machine's own: a filesystem also mounted somewhere else stays the
// machine's. The name is the first mount point's volume name; one volume's
// mounts all carry the same one.
func kubernetesVolumeName(mountPoints []string) *string {
	name := ""
	for _, mountPoint := range mountPoints {
		volume, ok := kubernetesPodVolumeName(mountPoint)
		if !ok {
			return nil
		}
		if name == "" {
			name = volume
		}
	}
	if name == "" {
		return nil
	}
	return &name
}

func kubernetesPodVolumeName(mountPoint string) (string, bool) {
	parts := strings.Split(strings.Trim(mountPoint, "/"), "/")
	for index := 0; index+4 < len(parts); index++ {
		if parts[index] != "pods" || parts[index+2] != "volumes" || !strings.HasPrefix(parts[index+3], "kubernetes.io~") {
			continue
		}
		rest := parts[index+5:]
		if len(rest) == 0 || (len(rest) == 1 && rest[0] == "mount") {
			return parts[index+4], true
		}
	}
	return "", false
}

// FilesystemUsage is how full one filesystem is now, named by its device.
// A filesystem the node could not measure carries the reason and no numbers.
type FilesystemUsage struct {
	Device         string
	TotalBytes     uint64
	UsedBytes      uint64
	AvailableBytes uint64
	UsedPercent    float64
	// Files it can hold, and how many more; nil when the filesystem does not
	// count them (it reports a total of zero).
	InodesTotal *uint64
	InodesFree  *uint64
	// The complete reason the node could not measure it; empty when it could.
	Error string
}

// nonLocalFilesystemTypes are the filesystems that are not storage on this
// machine's disks: in-memory, pseudo, container-layered, and network ones.
var nonLocalFilesystemTypes = map[string]bool{
	"tmpfs": true, "devtmpfs": true, "ramfs": true, "overlay": true, "squashfs": true,
	"proc": true, "sysfs": true, "cgroup": true, "cgroup2": true, "devpts": true,
	"mqueue": true, "debugfs": true, "tracefs": true, "securityfs": true,
	"pstore": true, "bpf": true, "configfs": true, "fusectl": true, "hugetlbfs": true,
	"autofs": true, "binfmt_misc": true, "efivarfs": true, "rpc_pipefs": true,
	"nsfs": true, "fuse.lxcfs": true, "fuse.portal": true, "nfs": true, "nfs4": true,
	"cifs": true, "smb3": true, "fuse.sshfs": true, "ceph": true, "glusterfs": true,
}

// partitionsRead and usageRead are the mount table and usage seams;
// sysBlockReadDir and sysBlockReadFile the sysfs disk seams. Injectable for
// tests.
var (
	partitionsRead  = func() ([]disk.PartitionStat, error) { return disk.Partitions(false) }
	usageRead       = disk.Usage
	sysBlockReadDir = func() ([]os.DirEntry, error) { return os.ReadDir("/sys/block") }
	//nolint:gosec // paths assembled from sysfs block device names plus constant field names from code; never operator input
	sysBlockReadFile = os.ReadFile
	// sysBlockSlaves lists the devices a device-mapper or md device is built
	// on, to trace a logical volume to its disk.
	sysBlockSlaves = func(name string) ([]os.DirEntry, error) {
		return os.ReadDir(filepath.Join("/sys/class/block", name, "slaves"))
	}
	// deviceResolve turns a mount table device into its kernel block name
	// ("/dev/mapper/vg-lv" -> "dm-1").
	deviceResolve = func(device string) (string, error) {
		resolved, err := filepath.EvalSymlinks(device)
		if err != nil {
			return "", err
		}
		return filepath.Base(resolved), nil
	}
	// partitionParent names the disk a partition belongs to ("nvme0n1p1" ->
	// "nvme0n1"), by the partition's own sysfs entry.
	partitionParent = func(name string) (string, bool) {
		resolved, err := filepath.EvalSymlinks(filepath.Join("/sys/class/block", name))
		if err != nil {
			return "", false
		}
		if _, err := os.Stat(filepath.Join(resolved, "partition")); err != nil {
			return "", false
		}
		return filepath.Base(filepath.Dir(resolved)), true
	}
)

// linuxDisks reads the machine's whole disks from /sys/block, sorted by
// name. Virtual devices (loop, ram, zram, device-mapper, md) are not disks,
// and neither is a device without media (size 0).
func linuxDisks() []diskIdentity {
	entries, err := sysBlockReadDir()
	if err != nil {
		return nil
	}
	disks := make([]diskIdentity, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if isVirtualBlockDevice(name) {
			continue
		}
		base := filepath.Join("/sys/block", name)
		read := func(field string) *string {
			content, err := sysBlockReadFile(filepath.Join(base, field))
			if err != nil {
				return nil
			}
			value := strings.TrimSpace(string(content))
			if value == "" {
				return nil
			}
			return &value
		}
		entryDisk := diskIdentity{Name: name, Model: read("device/model"), Vendor: read("device/vendor")}
		if sectors := read("size"); sectors != nil {
			// sysfs counts 512-byte sectors whatever the device's own sector size.
			if count, err := strconv.ParseUint(*sectors, 10, 64); err == nil && count > 0 {
				size := count * 512
				entryDisk.SizeBytes = &size
			}
		}
		if removable := read("removable"); removable != nil {
			value := *removable == "1"
			entryDisk.Removable = &value
		}
		entryDisk.Media = diskMedia(name, read("queue/rotational"))
		if entryDisk.SizeBytes == nil {
			// No media: an empty card reader, an empty optical drive, a BMC's
			// virtual disk with nothing attached. It stores nothing.
			continue
		}
		disks = append(disks, entryDisk)
	}
	sort.Slice(disks, func(i, j int) bool { return disks[i].Name < disks[j].Name })
	return disks
}

func isVirtualBlockDevice(name string) bool {
	for _, prefix := range []string{"loop", "ram", "zram", "dm-", "md", "sr", "nbd"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func diskMedia(name string, rotational *string) *string {
	media := ""
	switch {
	case strings.HasPrefix(name, "nvme"):
		media = "nvme"
	case rotational != nil && *rotational == "0":
		media = "ssd"
	case rotational != nil && *rotational == "1":
		media = "hdd"
	default:
		return nil
	}
	return &media
}

// linuxFilesystems reads the local filesystems from the mount table, once
// per device, sorted by mount point. The mount point an operator reads a
// filesystem by is the shortest it is mounted at; the rest are kept.
// Container and Kubernetes bind mounts collapse into the filesystem they
// belong to.
func linuxFilesystems(disks []diskIdentity) []filesystemIdentity {
	partitions, err := partitionsRead()
	if err != nil {
		return nil
	}
	known := map[string]bool{}
	for _, entry := range disks {
		known[entry.Name] = true
	}
	byDevice := map[string]*filesystemIdentity{}
	mountPoints := map[string][]string{}
	for _, partition := range partitions {
		if nonLocalFilesystemTypes[partition.Fstype] || !strings.HasPrefix(partition.Device, "/dev/") {
			continue
		}
		device := partition.Device
		mountPoints[device] = append(mountPoints[device], partition.Mountpoint)
		if _, seen := byDevice[device]; seen {
			continue
		}
		readOnly := false
		for _, option := range partition.Opts {
			if option == "ro" {
				readOnly = true
			}
		}
		byDevice[device] = &filesystemIdentity{
			Device:   device,
			Type:     partition.Fstype,
			ReadOnly: readOnly,
			DiskName: diskOf(device, known),
		}
	}
	filesystems := make([]filesystemIdentity, 0, len(byDevice))
	for device, filesystem := range byDevice {
		points := dedupeSortedStrings(sortedByLengthThenName(mountPoints[device]))
		filesystem.MountPoint = points[0]
		filesystem.OtherMountPoints = append([]string{}, points[1:]...)
		filesystem.KubernetesVolumeName = kubernetesVolumeName(points)
		sort.Strings(filesystem.OtherMountPoints)
		filesystems = append(filesystems, *filesystem)
	}
	sort.Slice(filesystems, func(i, j int) bool { return filesystems[i].MountPoint < filesystems[j].MountPoint })
	return filesystems
}

// sortedByLengthThenName orders mount points shortest first, so the first is
// the one an operator reads the filesystem by.
func sortedByLengthThenName(points []string) []string {
	sorted := append([]string{}, points...)
	sort.Slice(sorted, func(i, j int) bool {
		if len(sorted[i]) != len(sorted[j]) {
			return len(sorted[i]) < len(sorted[j])
		}
		return sorted[i] < sorted[j]
	})
	// dedupeSortedStrings needs equal values adjacent; they are, sharing a length.
	return sorted
}

// diskOf traces a filesystem's device to the whole disk it lives on: a
// partition's parent, or, for a logical volume or RAID, the disk under its
// first underlying device. Nil when it cannot be traced to a known disk.
func diskOf(device string, known map[string]bool) *string {
	name, err := deviceResolve(device)
	if err != nil {
		return nil
	}
	for range 8 { // bounded: device-mapper stacks are a few levels deep
		if known[name] {
			return &name
		}
		if parent, ok := partitionParent(name); ok {
			name = parent
			continue
		}
		slaves, err := sysBlockSlaves(name)
		if err != nil || len(slaves) == 0 {
			return nil
		}
		names := make([]string, 0, len(slaves))
		for _, slave := range slaves {
			names = append(names, slave.Name())
		}
		sort.Strings(names)
		name = names[0]
	}
	return nil
}

// FilesystemUsages measures every local filesystem of this machine now, once
// per device, sorted by device. A filesystem the node cannot measure (its
// mount point unreadable to the node's account) carries the complete reason,
// never zeroes. The mount table itself failing is the caller's error.
func FilesystemUsages() ([]FilesystemUsage, error) {
	partitions, err := partitionsRead()
	if err != nil {
		return nil, fmt.Errorf("could not read this machine's mounted filesystems: %w", err)
	}
	mountPoints := map[string][]string{}
	for _, partition := range partitions {
		if nonLocalFilesystemTypes[partition.Fstype] || !strings.HasPrefix(partition.Device, "/dev/") {
			continue
		}
		mountPoints[partition.Device] = append(mountPoints[partition.Device], partition.Mountpoint)
	}
	devices := make([]string, 0, len(mountPoints))
	for device := range mountPoints {
		devices = append(devices, device)
	}
	sort.Strings(devices)
	usages := make([]FilesystemUsage, 0, len(devices))
	for _, device := range devices {
		// The first readable mount point measures the filesystem: every mount
		// of one device reports the same numbers.
		var lastErr error
		measured := false
		for _, mountPoint := range sortedByLengthThenName(mountPoints[device]) {
			usage, err := usageRead(mountPoint)
			if err != nil {
				lastErr = fmt.Errorf("%s: %w", mountPoint, err)
				continue
			}
			measuredUsage := FilesystemUsage{
				Device:         device,
				TotalBytes:     usage.Total,
				UsedBytes:      usage.Used,
				AvailableBytes: usage.Free,
				UsedPercent:    usage.UsedPercent,
			}
			if usage.InodesTotal > 0 {
				inodesTotal, inodesFree := usage.InodesTotal, usage.InodesFree
				measuredUsage.InodesTotal, measuredUsage.InodesFree = &inodesTotal, &inodesFree
			}
			usages = append(usages, measuredUsage)
			measured = true
			break
		}
		if !measured {
			usages = append(usages, FilesystemUsage{
				Device: device,
				Error:  fmt.Sprintf("could not measure the filesystem on %s: %v", device, lastErr),
			})
		}
	}
	return usages, nil
}
