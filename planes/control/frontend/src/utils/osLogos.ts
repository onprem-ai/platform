import type { InferenceNodeOverview } from '@/stores/liveStats'

export interface OsLogo {
  src: string
  alt: string
  className: string
}

// The monochrome marks are black paths: invert them on the dark theme, as the
// Apple mark always was.
const MONOCHROME = 'dark:invert dark:brightness-200'

const APPLE_LOGO: OsLogo = { src: '/img/vendor-logos/apple.svg', alt: 'Apple', className: MONOCHROME }
const WINDOWS_LOGO: OsLogo = { src: '/img/vendor-logos/windows.svg', alt: 'Windows', className: MONOCHROME }
const LINUX_LOGO: OsLogo = { src: '/img/vendor-logos/linux.svg', alt: 'Linux', className: MONOCHROME }

// A Linux node's operating system name is its /etc/os-release NAME ("Rocky
// Linux", "Fedora Linux", "Ubuntu", "Red Hat Enterprise Linux"). The first
// distribution whose pattern matches it wins; a Linux node whose distribution
// is not listed shows the Linux mark, never another distribution's logo.
const LINUX_DISTRIBUTION_LOGOS: ReadonlyArray<{ pattern: RegExp, logo: OsLogo }> = [
  { pattern: /\bubuntu\b/, logo: { src: '/img/vendor-logos/ubuntu-simple-icons.svg', alt: 'Ubuntu', className: MONOCHROME } },
  { pattern: /\brocky\b/, logo: { src: '/img/vendor-logos/rockylinux.svg', alt: 'Rocky Linux', className: MONOCHROME } },
  { pattern: /\balma\s?linux\b/, logo: { src: '/img/vendor-logos/almalinux.svg', alt: 'AlmaLinux', className: MONOCHROME } },
  { pattern: /\bcentos\b/, logo: { src: '/img/vendor-logos/centos.svg', alt: 'CentOS', className: MONOCHROME } },
  { pattern: /\bred hat\b|\brhel\b/, logo: { src: '/img/vendor-logos/redhat.svg', alt: 'Red Hat', className: MONOCHROME } },
  { pattern: /\bfedora\b/, logo: { src: '/img/vendor-logos/fedora.svg', alt: 'Fedora', className: MONOCHROME } },
  { pattern: /\bdebian\b/, logo: { src: '/img/vendor-logos/debian.svg', alt: 'Debian', className: MONOCHROME } },
  { pattern: /\barch linux\b/, logo: { src: '/img/vendor-logos/archlinux.svg', alt: 'Arch Linux', className: MONOCHROME } },
  { pattern: /\bopensuse\b|\bsuse\b|\bsles\b/, logo: { src: '/img/vendor-logos/opensuse.svg', alt: 'openSUSE', className: MONOCHROME } },
]

export const osLogoForNode = (node: InferenceNodeOverview): OsLogo | null => {
  const operatingSystem = node.hardware_inventory?.operating_system
  const operatingSystemId = operatingSystem?.id
  const operatingSystemName = operatingSystem?.name?.toLowerCase() ?? ''
  const kernelName = operatingSystem?.kernel_name?.toLowerCase() ?? ''

  if (operatingSystemId === 'macos' || kernelName === 'darwin' || operatingSystemName.includes('macos')) {
    return APPLE_LOGO
  }
  if (operatingSystemId === 'windows' || kernelName === 'windows' || operatingSystemName.includes('windows')) {
    return WINDOWS_LOGO
  }
  if (operatingSystemId === 'linux' || kernelName === 'linux') {
    const distribution = LINUX_DISTRIBUTION_LOGOS.find(({ pattern }) => pattern.test(operatingSystemName))
    return distribution?.logo ?? LINUX_LOGO
  }
  return null
}
