import { describe, expect, it } from 'vitest'

import type { InferenceNodeOverview } from '@/stores/liveStats'
import type { KeyedNodeHardwareInventory } from '@/types'
import { computeDeviceFixture, inferenceNodeInventoryEntryFixture } from '@/testing/inferenceNodeInventoryFixture'
import { defaultServerImage, deviceImageForNode, imageForComputeDevice } from '@/utils/deviceImages'

type Processor = KeyedNodeHardwareInventory['processors_by_id'][string]

const cpu = (model: string): Processor => ({
  processor_id: 'socket-0',
  kind: 'cpu',
  vendor: 'amd',
  model,
  display_name: null,
  architecture: 'x86_64',
  instruction_set: null,
  identity_source: null,
})

const nodeWith = (
  system: Partial<KeyedNodeHardwareInventory['system']>,
  processors: Processor[] = [],
  gpuDisplayName: string | null = null,
): InferenceNodeOverview => {
  const overview = inferenceNodeInventoryEntryFixture([
    gpuDisplayName === null
      ? computeDeviceFixture({ model: 'nvidia-rtx-pro-6000-blackwell' })
      : computeDeviceFixture({ model: 'nvidia-h200', display_name: gpuDisplayName }),
  ]).overview
  const inventory = overview.hardware_inventory as KeyedNodeHardwareInventory
  return {
    ...overview,
    hardware_inventory: {
      ...inventory,
      system: { ...inventory.system, ...system },
      processors_by_id: Object.fromEntries(processors.map((processor, index) => [`socket-${index}`, processor])),
    },
  }
}

/** A machine on a board with GPUs: the board's canonical model id, and how
 * many GPUs of one model and driver name. */
const machineOnBoard = (
  boardModel: string | null,
  gpuCount: number,
  gpu: { model: string, display_name: string } = {
    model: 'nvidia-rtx-pro-6000-blackwell', display_name: 'NVIDIA RTX PRO 6000 Blackwell Server Edition',
  },
  system: Partial<KeyedNodeHardwareInventory['system']> = { model: 'asus-system-product-name-system-version' },
): InferenceNodeOverview => {
  const overview = inferenceNodeInventoryEntryFixture(
    Array.from({ length: gpuCount }, (_, index) => computeDeviceFixture({ compute_device_id: `gpu-${index}`, ...gpu })),
  ).overview
  const inventory = overview.hardware_inventory as KeyedNodeHardwareInventory
  return {
    ...overview,
    hardware_inventory: {
      ...inventory,
      system: { ...inventory.system, ...system },
      baseboard: boardModel === null
        ? null
        : {
            vendor: 'asustek-computer-inc', vendor_display_name: 'ASUSTeK COMPUTER INC.', model: boardModel,
            model_identifier: null, version: null, serial: null,
          },
    },
  }
}

const S2_IMAGE = '/img/devices/onprem-ai-s2.webp'
const COMINO_IMAGE = '/img/devices/comino-grando-server.webp'

describe('deviceImageForNode: machines on a standard board', () => {
  it('shows the S2 for its board with one or two RTX PRO 6000 Blackwell GPUs', () => {
    for (const count of [1, 2]) {
      expect(deviceImageForNode(machineOnBoard('proart-x870e-creator-wifi', count)).src).toBe(S2_IMAGE)
    }
  })

  it('does not take the S2 for the same board with other GPUs, other counts, or another board', () => {
    const rtx5090 = { model: 'nvidia-geforce-rtx-5090', display_name: 'NVIDIA GeForce RTX 5090' }
    for (const node of [
      machineOnBoard('proart-x870e-creator-wifi', 0),
      machineOnBoard('proart-x870e-creator-wifi', 3),
      machineOnBoard('proart-x870e-creator-wifi', 2, rtx5090),
      machineOnBoard('pro-ws-wrx90e-sage-se', 2),
      machineOnBoard(null, 2),
    ]) {
      expect(deviceImageForNode(node)).toEqual(defaultServerImage)
    }
  })

  it('takes the S2 and the Comino Grando from the display name the operator set, whatever the hardware', () => {
    expect(deviceImageForNode(machineOnBoard(null, 0, undefined, { display_name: 'onprem.ai S2 #3' })).src)
      .toBe(S2_IMAGE)
    expect(deviceImageForNode(machineOnBoard('genoad8x-2t-bcm', 8, undefined, { display_name: 'Comino Grando Server' })).src)
      .toBe(COMINO_IMAGE)
  })

  it('shows the Comino Grando for its board with eight GPUs, and not with fewer or on another board', () => {
    expect(deviceImageForNode(machineOnBoard('turind8x-2t-500w', 8)).src).toBe(COMINO_IMAGE)
    expect(deviceImageForNode(machineOnBoard('turind8x-2t-500w', 4))).toEqual(defaultServerImage)
    expect(deviceImageForNode(machineOnBoard('genoad8x-2t-bcm', 8))).toEqual(defaultServerImage)
  })

  it('keeps an S2 whose firmware reports its model id', () => {
    expect(deviceImageForNode(machineOnBoard(null, 2, undefined, { model: 'onprem-ai-s2' })).src).toBe(S2_IMAGE)
  })
})

describe('deviceImageForNode', () => {
  it('shows the generic server for an unmapped machine with Blackwell GPUs, never the GPU image', () => {
    const node = nodeWith({ model: 'supermicro-as-4125gs' })
    const blackwell = imageForComputeDevice(
      Object.values(node.hardware_inventory!.compute_devices_by_id)[0],
    )

    expect(deviceImageForNode(node)).toEqual(defaultServerImage)
    expect(defaultServerImage.src).toBe('/img/devices/server-generic.png')
    expect(blackwell?.src).toBe('/img/devices/nvidia-rtx-pro-6000-blackwell.webp')
  })

  it('shows the generic server when the node reported no hardware inventory', () => {
    const node = { ...nodeWith({}), hardware_inventory: null }
    expect(deviceImageForNode(node)).toEqual(defaultServerImage)
  })

  it('shows a mapped system model', () => {
    expect(deviceImageForNode(nodeWith({ model: 'dell-poweredge-r7715' })).src)
      .toBe('/img/devices/dell-poweredge-r7715.webp')
  })

  it('shows the Dell 2U server for a PowerEdge of the R7 line, as a node reports it', () => {
    for (const model of ['dell-inc-poweredge-r7725', 'dell-inc-poweredge-r760xa', 'dell-poweredge-r7625']) {
      expect(deviceImageForNode(nodeWith({ model })).src).toBe('/img/devices/dell-poweredge-2u.webp')
    }
  })

  it('keeps the generic server for a 1U PowerEdge and the R7715 its own image', () => {
    expect(deviceImageForNode(nodeWith({ model: 'dell-inc-poweredge-r660' }))).toEqual(defaultServerImage)
    expect(deviceImageForNode(nodeWith({ model: 'dell-poweredge-r7715' })).src)
      .toBe('/img/devices/dell-poweredge-r7715.webp')
  })

  it('shows the HGX H200 chassis for a machine with H200 SXM GPUs and no picture of its own', () => {
    expect(deviceImageForNode(nodeWith({ model: 'supermicro-sys-821ge-tnhr' }, [], 'NVIDIA H200')))
      .toEqual({ src: '/img/devices/nvidia-hgx-h200-server.webp', alt: 'NVIDIA HGX H200 server' })
  })

  it('keeps the machine\'s own picture over the HGX chassis', () => {
    expect(deviceImageForNode(nodeWith({ model: 'dell-poweredge-xe7745' }, [], 'NVIDIA H200')).src)
      .toBe('/img/devices/dell-poweredge-xe7745.webp')
  })

  it('shows a machine with H200 NVL cards like any other: Dell 2U only for a Dell R7, else the generic server', () => {
    expect(deviceImageForNode(nodeWith({ model: 'supermicro-as-4125gs' }, [], 'NVIDIA H200 NVL')))
      .toEqual(defaultServerImage)
    expect(deviceImageForNode(nodeWith({ model: 'dell-inc-poweredge-r760xa' }, [], 'NVIDIA H200 NVL')).src)
      .toBe('/img/devices/dell-poweredge-2u.webp')
  })

  it('shows the HGX H200 board on an H200 GPU tile', () => {
    expect(imageForComputeDevice(computeDeviceFixture({ model: 'nvidia-h200', display_name: 'NVIDIA H200' }))?.src)
      .toBe('/img/devices/nvidia-h200.webp')
  })

  it('shows the PCIe card on an H200 NVL GPU tile, though both are nvidia-h200', () => {
    const image = imageForComputeDevice(
      computeDeviceFixture({ model: 'nvidia-h200', display_name: 'NVIDIA H200 NVL' }),
    )
    expect(image).toEqual({ src: '/img/devices/nvidia-h200-nvl.webp', alt: 'NVIDIA H200 NVL PCIe card' })
  })

  it('shows the Ryzen AI Max machine for an AMD Ryzen AI Max+ 395 w/ Radeon 8060S processor', () => {
    const node = nodeWith({ model: null }, [cpu('amd-ryzen-ai-max-395-w-radeon-8060s')])
    expect(deviceImageForNode(node).src).toBe('/img/devices/amd-ryzen-ai-max.webp')
  })

  it('does not match a processor that only shares a prefix spelling', () => {
    const node = nodeWith({ model: null }, [cpu('amd-ryzen-ai-maximum')])
    expect(deviceImageForNode(node)).toEqual(defaultServerImage)
  })
})
