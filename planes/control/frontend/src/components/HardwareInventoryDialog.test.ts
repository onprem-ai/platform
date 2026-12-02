import { afterEach, describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'

import HardwareInventoryDialog from '@/components/HardwareInventoryDialog.vue'
import type { KeyedNodeHardwareInventory } from '@/types'

/** One inventory with exactly the identity facts the test cares about. */
function inventory(overrides: {
  machine_id?: string | null
  macs?: string[]
  product_uuid?: string | null
}): KeyedNodeHardwareInventory {
  return {
    schema_version: 3,
    observed_at: '2026-09-20T12:00:00Z',
    operating_system: {
      id: 'linux', name: null, version: null, build_id: null, architecture: null,
      description: null, kernel_name: null, kernel_version: null,
      libc_name: null, libc_version: null,
      machine_id: overrides.machine_id ?? null,
    },
    system: {
      vendor: null, model: null, model_identifier: null, display_name: null,
      sku: null, environment_type: null, identity_source: null,
      vendor_display_name: null, product_name: null, product_version: null,
      product_family: null, product_uuid: overrides.product_uuid ?? null,
      serial: null, chassis_serial: null,
    },
    baseboard: null,
    firmware: null,
    processors_by_id: {},
    compute_devices_by_id: {},
    tpm_ek_public_key: null,
    network_interface_mac_addresses: overrides.macs ?? [],
    disk_serial_numbers: [],
    disks: [],
    filesystems: [],
  logical_cpu_count: null,
  physical_cpu_core_count: null,
  memory_total_bytes: null,
  swap_total_bytes: null,
  }
}

const props = {
  open: true,
  nodeName: 'gpu-1',
  inferenceNodeId: 'node-1',
  inferenceNodeVersion: 'v1',
}

let wrapper: ReturnType<typeof mount> | null = null

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
})

async function mountDialog(withInventory: KeyedNodeHardwareInventory): Promise<void> {
  wrapper = mount(HardwareInventoryDialog, {
    props: { ...props, inventory: withInventory },
    attachTo: document.body,
  })
  // The dialog's content mounts on its own tick; settle like the other
  // dialog tests do before reading the body.
  for (let attempt = 0; attempt < 3; attempt += 1) {
    await new Promise((resolve) => setTimeout(resolve, 0))
  }
}

function sectionText(): string {
  const section = document.body.querySelector('[data-testid="machine-identity-section"]')
  return section?.textContent ?? ''
}

describe('the machine identity section', () => {
  it('a node reporting no identity facts gets one explanatory sentence, not a wall of not-reported rows', async () => {
    await mountDialog(inventory({}))

    expect(
      document.body.querySelector('[data-testid="machine-identity-not-reported"]')?.textContent
    ).toContain('does not report machine identity')
    // None of the per-field rows render: the explanation is the whole story.
    expect(sectionText()).not.toContain('Serial number')
    expect(sectionText()).not.toContain('not reported')
  })

  it('a reporting node renders the facts it answered', async () => {
    await mountDialog(inventory({
      machine_id: '7c86070da4cc42058e04947b087fdf2e',
      macs: ['aa:bb:cc:dd:ee:01'],
      product_uuid: '4c4c4544-0042-3510-8054-b4c04f4e3510',
    }))

    expect(sectionText()).toContain('7c86070da4cc42058e04947b087fdf2e')
    expect(sectionText()).toContain('4c4c4544-0042-3510-8054-b4c04f4e3510')
    expect(sectionText()).toContain('aa:bb:cc:dd:ee:01')
    // The one-line explanation is for the other case and stays away.
    expect(
      document.body.querySelector('[data-testid="machine-identity-not-reported"]')
    ).toBeNull()
  })

  it('a reporting node keeps its unreadable facts honest', async () => {
    await mountDialog(inventory({ machine_id: '7c86070da4cc42058e04947b087fdf2e' }))

    // The TPM row explains the read, not the absence of the chip.
    expect(sectionText()).toContain('not readable on this machine')
    // An answered-but-empty fact says so plainly.
    expect(sectionText()).toContain('not reported')
  })

  it('a snapshot predating the fingerprint lists draws them as not reported, not a crash', async () => {
    // The page and the control plane on different versions: the inventory
    // arrived before the release that reports these lists, so the fields are
    // simply absent. The dialog must render what it gets and mark the
    // absence, never throw over a field it did not receive.
    const predating = inventory({ machine_id: '7c86070da4cc42058e04947b087fdf2e' })
    const withoutFingerprintLists: Partial<KeyedNodeHardwareInventory> = predating
    delete withoutFingerprintLists.network_interface_mac_addresses
    delete withoutFingerprintLists.disk_serial_numbers

    await mountDialog(withoutFingerprintLists as KeyedNodeHardwareInventory)

    // The identity rows render whatever the snapshot answered, and the two
    // lists the release expects show the section's own absence marker.
    expect(sectionText()).toContain('Network addresses')
    expect(sectionText()).toContain('Disk serial numbers')
    expect(sectionText()).toContain('not reported')
  })
})
