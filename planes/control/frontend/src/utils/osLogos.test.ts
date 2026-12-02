import { describe, expect, it } from 'vitest'

import type { InferenceNodeOverview } from '@/stores/liveStats'
import type { KeyedNodeHardwareInventory } from '@/types'
import { inferenceNodeInventoryEntryFixture } from '@/testing/inferenceNodeInventoryFixture'
import { osLogoForNode } from '@/utils/osLogos'

type OperatingSystem = NonNullable<KeyedNodeHardwareInventory['operating_system']>

const nodeRunning = (operatingSystem: Partial<OperatingSystem>): InferenceNodeOverview => {
  const overview = inferenceNodeInventoryEntryFixture().overview
  const inventory = overview.hardware_inventory as KeyedNodeHardwareInventory
  return {
    ...overview,
    hardware_inventory: {
      ...inventory,
      operating_system: { ...inventory.operating_system!, ...operatingSystem },
    },
  }
}

const linux = (name: string) => nodeRunning({ id: 'linux', name, kernel_name: 'Linux' })

describe('osLogoForNode', () => {
  it.each([
    ['Ubuntu', 'ubuntu-simple-icons.svg', 'Ubuntu'],
    ['Rocky Linux', 'rockylinux.svg', 'Rocky Linux'],
    ['Fedora Linux', 'fedora.svg', 'Fedora'],
    ['Debian GNU/Linux', 'debian.svg', 'Debian'],
    ['Red Hat Enterprise Linux', 'redhat.svg', 'Red Hat'],
    ['AlmaLinux', 'almalinux.svg', 'AlmaLinux'],
    ['CentOS Stream', 'centos.svg', 'CentOS'],
    ['Arch Linux', 'archlinux.svg', 'Arch Linux'],
    ['openSUSE Leap', 'opensuse.svg', 'openSUSE'],
    ['SLES', 'opensuse.svg', 'openSUSE'],
  ])('shows the %s distribution logo', (name, file, alt) => {
    const logo = osLogoForNode(linux(name))
    expect(logo?.src).toBe(`/img/vendor-logos/${file}`)
    expect(logo?.alt).toBe(alt)
  })

  it('shows the Linux mark, not the Ubuntu logo, for an unlisted distribution', () => {
    expect(osLogoForNode(linux('Gentoo'))?.alt).toBe('Linux')
    expect(osLogoForNode(nodeRunning({ id: 'linux', name: null, kernel_name: 'Linux' }))?.alt).toBe('Linux')
  })

  it('shows the Apple logo for macOS', () => {
    expect(osLogoForNode(nodeRunning({ id: 'macos', name: 'macOS', kernel_name: 'Darwin' }))?.alt).toBe('Apple')
  })

  it('shows the Windows logo for a Windows node', () => {
    const logo = osLogoForNode(nodeRunning({ id: 'windows', name: 'Windows', kernel_name: 'Windows' }))
    expect(logo?.src).toBe('/img/vendor-logos/windows.svg')
  })

  it('shows no logo for an operating system it has none for', () => {
    expect(osLogoForNode(nodeRunning({ id: 'freebsd', name: 'FreeBSD', kernel_name: 'FreeBSD' }))).toBeNull()
    expect(osLogoForNode({ ...linux('Ubuntu'), hardware_inventory: null })).toBeNull()
  })
})
