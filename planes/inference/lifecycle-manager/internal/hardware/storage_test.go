package hardware

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shirou/gopsutil/v4/disk"
)

// The machine's storage, read through the seams: disks from sysfs, every
// local filesystem once however often it is mounted, and usage per
// filesystem with the reason where the node cannot measure it.

func overrideStorageSeams(
	t *testing.T,
	partitions []disk.PartitionStat,
	usage map[string]*disk.UsageStat,
	sysBlock map[string]string,
	resolve map[string]string,
	parents map[string]string,
	slaves map[string][]string,
) {
	t.Helper()
	originalPartitions, originalUsage := partitionsRead, usageRead
	originalReadDir, originalReadFile := sysBlockReadDir, sysBlockReadFile
	originalSlaves, originalResolve, originalParent := sysBlockSlaves, deviceResolve, partitionParent
	partitionsRead = func() ([]disk.PartitionStat, error) { return partitions, nil }
	usageRead = func(mountPoint string) (*disk.UsageStat, error) {
		if value, ok := usage[mountPoint]; ok {
			return value, nil
		}
		return nil, os.ErrPermission
	}
	sysBlockReadDir = func() ([]os.DirEntry, error) {
		names := map[string]bool{}
		for path := range sysBlock {
			names[strings.Split(strings.TrimPrefix(path, "/sys/block/"), "/")[0]] = true
		}
		entries := []os.DirEntry{}
		for name := range names {
			entries = append(entries, fakeDirEntry{name: name})
		}
		return entries, nil
	}
	sysBlockReadFile = func(path string) ([]byte, error) {
		if value, ok := sysBlock[path]; ok {
			return []byte(value + "\n"), nil
		}
		return nil, os.ErrNotExist
	}
	deviceResolve = func(device string) (string, error) {
		if value, ok := resolve[device]; ok {
			return value, nil
		}
		return filepath.Base(device), nil
	}
	partitionParent = func(name string) (string, bool) {
		parent, ok := parents[name]
		return parent, ok
	}
	sysBlockSlaves = func(name string) ([]os.DirEntry, error) {
		entries := []os.DirEntry{}
		for _, slave := range slaves[name] {
			entries = append(entries, fakeDirEntry{name: slave})
		}
		return entries, nil
	}
	t.Cleanup(func() {
		partitionsRead, usageRead = originalPartitions, originalUsage
		sysBlockReadDir, sysBlockReadFile = originalReadDir, originalReadFile
		sysBlockSlaves, deviceResolve, partitionParent = originalSlaves, originalResolve, originalParent
	})
}

// A machine shaped like the dev host: one NVMe disk, an empty virtual disk,
// a root logical volume, an EFI partition, a data volume mounted again by
// Kubernetes and a container runtime, and the pseudo filesystems every Linux
// machine has.
func devHostStorage(t *testing.T) {
	overrideStorageSeams(t,
		[]disk.PartitionStat{
			{Device: "/dev/mapper/vg-root", Mountpoint: "/", Fstype: "btrfs", Opts: []string{"rw"}},
			{Device: "/dev/nvme0n1p1", Mountpoint: "/boot/efi", Fstype: "vfat", Opts: []string{"rw"}},
			{Device: "/dev/mapper/vg-data", Mountpoint: "/persistent", Fstype: "xfs", Opts: []string{"rw"}},
			{Device: "/dev/mapper/vg-data", Mountpoint: "/var/lib/kubelet/pods/abc/volumes/x", Fstype: "xfs", Opts: []string{"rw"}},
			{Device: "/dev/mapper/vg-data", Mountpoint: "/persistent/kubelet/pods/abc/volumes/x", Fstype: "xfs", Opts: []string{"rw"}},
			{Device: "tmpfs", Mountpoint: "/run", Fstype: "tmpfs"},
			{Device: "overlay", Mountpoint: "/var/lib/docker/overlay2/abc/merged", Fstype: "overlay"},
			{Device: "/dev/loop0", Mountpoint: "/snap/core/1", Fstype: "squashfs", Opts: []string{"ro"}},
			{Device: "/dev/mapper/vg-pod", Mountpoint: "/var/lib/kubelet/pods/def/volumes/kubernetes.io~csi/pvc-46be18c8/mount", Fstype: "ext4", Opts: []string{"ro"}},
			{Device: "/dev/mapper/vg-pod", Mountpoint: "/persistent/kubelet/pods/def/volumes/kubernetes.io~csi/pvc-46be18c8/mount", Fstype: "ext4", Opts: []string{"ro"}},
		},
		map[string]*disk.UsageStat{
			"/":           {Total: 1000, Used: 400, Free: 600, UsedPercent: 40},
			"/boot/efi":   {Total: 100, Used: 1, Free: 99, UsedPercent: 1},
			"/persistent": {Total: 8000, Used: 5400, Free: 2600, UsedPercent: 67.5},
		},
		map[string]string{
			"/sys/block/nvme0n1/size":             "1953525168",
			"/sys/block/nvme0n1/device/model":     "WD_BLACK SN7100 1TB",
			"/sys/block/nvme0n1/removable":        "0",
			"/sys/block/nvme0n1/queue/rotational": "0",
			"/sys/block/sda/size":                 "0",
			"/sys/block/sda/device/model":         "Virtual HDisk0",
			"/sys/block/sda/removable":            "1",
			"/sys/block/dm-0/size":                "134217728",
			"/sys/block/loop0/size":               "100",
		},
		map[string]string{
			"/dev/mapper/vg-root": "dm-0", "/dev/mapper/vg-data": "dm-1", "/dev/mapper/vg-pod": "dm-9",
			"/dev/nvme0n1p1": "nvme0n1p1",
		},
		map[string]string{"nvme0n1p1": "nvme0n1", "nvme0n1p2": "nvme0n1"},
		map[string][]string{"dm-0": {"nvme0n1p2"}, "dm-1": {"nvme0n1p2"}, "dm-9": {"dm-1"}},
	)
}

func TestLinuxDisksAreTheWholeDisksWithMediaAndTheirFacts(t *testing.T) {
	devHostStorage(t)
	disks := linuxDisks()
	// The empty virtual disk stores nothing; device-mapper and loop devices
	// are not disks.
	if len(disks) != 1 || disks[0].Name != "nvme0n1" {
		t.Fatalf("disks = %+v, want only nvme0n1", disks)
	}
	nvme := disks[0]
	if deref(nvme.Model) != "WD_BLACK SN7100 1TB" || nvme.SizeBytes == nil || *nvme.SizeBytes != 1953525168*512 {
		t.Fatalf("nvme = %+v, want its model and 512-byte-sector size", nvme)
	}
	if deref(nvme.Media) != "nvme" || nvme.Removable == nil || *nvme.Removable {
		t.Fatalf("nvme media/removable = %v/%v, want nvme, not removable", deref(nvme.Media), nvme.Removable)
	}
}

func TestLinuxFilesystemsAreEachLocalFilesystemOnceByItsShortestMountPoint(t *testing.T) {
	devHostStorage(t)
	filesystems := linuxFilesystems(linuxDisks())
	mountPoints := []string{}
	for _, filesystem := range filesystems {
		mountPoints = append(mountPoints, filesystem.MountPoint)
	}
	// tmpfs, overlay and squashfs are not storage; the data volume's three
	// mounts are one filesystem.
	if !slices.Equal(mountPoints, []string{"/", "/boot/efi", "/persistent", "/var/lib/kubelet/pods/def/volumes/kubernetes.io~csi/pvc-46be18c8/mount"}) {
		t.Fatalf("mount points = %v", mountPoints)
	}
	data := filesystems[2]
	if data.Device != "/dev/mapper/vg-data" || data.Type != "xfs" {
		t.Fatalf("data = %+v", data)
	}
	if !slices.Equal(data.OtherMountPoints, []string{
		"/persistent/kubelet/pods/abc/volumes/x", "/var/lib/kubelet/pods/abc/volumes/x",
	}) {
		t.Fatalf("other mount points = %v", data.OtherMountPoints)
	}
	// Traced to the disk through the logical volume and its partition, even
	// two device-mapper levels down.
	for _, filesystem := range filesystems {
		if deref(filesystem.DiskName) != "nvme0n1" {
			t.Fatalf("%s disk = %s, want nvme0n1", filesystem.MountPoint, deref(filesystem.DiskName))
		}
	}
	if !filesystems[3].ReadOnly || filesystems[0].ReadOnly {
		t.Fatalf("read-only flags wrong: %+v", filesystems)
	}
	// Mounted only as a pod volume, wherever the kubelet's root is: a
	// Kubernetes volume, named. The data volume Kubernetes also mounts is
	// mounted at /persistent too, so it stays the machine's.
	if deref(filesystems[3].KubernetesVolumeName) != "pvc-46be18c8" {
		t.Fatalf("pod volume name = %s, want pvc-46be18c8", deref(filesystems[3].KubernetesVolumeName))
	}
	for _, filesystem := range filesystems[:3] {
		if filesystem.KubernetesVolumeName != nil {
			t.Fatalf("%s named a Kubernetes volume, want the machine's own", filesystem.MountPoint)
		}
	}
}

func TestFilesystemUsagesMeasureEachFilesystemOnceAndNameWhatCouldNotBeMeasured(t *testing.T) {
	devHostStorage(t)
	usages, err := FilesystemUsages()
	if err != nil {
		t.Fatalf("FilesystemUsages() error = %v", err)
	}
	byDevice := map[string]FilesystemUsage{}
	for _, usage := range usages {
		byDevice[usage.Device] = usage
	}
	if len(usages) != 4 {
		t.Fatalf("usages = %+v, want one per local filesystem", usages)
	}
	data := byDevice["/dev/mapper/vg-data"]
	if data.TotalBytes != 8000 || data.UsedBytes != 5400 || data.AvailableBytes != 2600 || data.UsedPercent != 67.5 || data.Error != "" {
		t.Fatalf("data = %+v", data)
	}
	// A filesystem the node's account may not read is reported with the
	// reason, never as zero usage and never dropped.
	pod := byDevice["/dev/mapper/vg-pod"]
	if pod.Error == "" || !strings.Contains(pod.Error, "/kubelet/pods/def/volumes/kubernetes.io~csi/pvc-46be18c8/mount") ||
		!strings.Contains(pod.Error, os.ErrPermission.Error()) {
		t.Fatalf("pod = %+v, want the mount point and the reason", pod)
	}
}

func TestFilesystemUsagesFailWithTheReasonWhenTheMountTableCannotBeRead(t *testing.T) {
	devHostStorage(t)
	partitionsRead = func() ([]disk.PartitionStat, error) { return nil, errors.New("/proc/self/mounts: no such file") }
	if _, err := FilesystemUsages(); err == nil || !strings.Contains(err.Error(), "/proc/self/mounts: no such file") {
		t.Fatalf("err = %v, want the mount table's reason", err)
	}
}

func TestInventoryCarriesDisksAndFilesystemsToTheWire(t *testing.T) {
	devHostStorage(t)
	disks := linuxDisks()
	inventory := Inventory{SchemaVersion: inventorySchemaVersion, Disks: disks, Filesystems: linuxFilesystems(disks)}
	message := inventory.ToProtobuf()
	if len(message.GetDisks()) != 1 || message.GetDisks()[0].GetModel() != "WD_BLACK SN7100 1TB" {
		t.Fatalf("disks = %v", message.GetDisks())
	}
	if len(message.GetFilesystems()) != 4 || message.GetFilesystems()[2].GetMountPoint() != "/persistent" ||
		len(message.GetFilesystems()[2].GetOtherMountPoints()) != 2 || message.GetFilesystems()[2].GetDiskName() != "nvme0n1" {
		t.Fatalf("filesystems = %v", message.GetFilesystems())
	}
}

func TestKubernetesVolumeNameReadsOnlyThePodVolumeLayout(t *testing.T) {
	for mountPoints, want := range map[string]string{
		"/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pvc-1/mount":    "pvc-1",
		"/persistent/kubelet/pods/uid/volumes/kubernetes.io~empty-dir/cache": "cache",
		// Not a pod volume's layout: the machine's own.
		"/persistent":                             "",
		"/var/lib/kubelet/pods/uid/mount":         "",
		"/data/pods/uid/volumes/custom~x/v/mount": "",
		"/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pvc-1/mount/deeper": "",
	} {
		got := kubernetesVolumeName([]string{mountPoints})
		if deref(got) != map[bool]string{true: want, false: "<nil>"}[want != ""] {
			t.Errorf("kubernetesVolumeName(%q) = %s, want %q", mountPoints, deref(got), want)
		}
	}
	// One mount point outside the layout keeps the filesystem the machine's.
	if got := kubernetesVolumeName([]string{"/srv", "/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pvc-1/mount"}); got != nil {
		t.Fatalf("mixed mounts = %s, want the machine's own", *got)
	}
}
