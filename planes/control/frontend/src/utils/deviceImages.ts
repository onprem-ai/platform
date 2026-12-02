import type { InferenceNodeOverview } from '@/stores/liveStats'
import type { ComputeDeviceIdentity } from '@/types'

export interface DeviceImage {
  src: string
  alt: string
}

// Keys are the canonical compute-device and system model ids an inference node
// reports in its hardware inventory, so a file is named after the key it serves
// plus its extension, for example apple-m4-pro.webp for 'apple-m4-pro'. Every
// image is lossy WebP, at most 1024 px on its longest side, except the generic
// server, a 410 px PNG with transparency as it was supplied.
const systemModelImages: Record<string, DeviceImage> = {
  'apple-macbook-pro-14-2021': {
    src: '/img/devices/apple-macbook-pro-14-2021.webp',
    alt: 'Apple MacBook Pro 14-inch (2021)',
  },
  'apple-mac-studio-2025': {
    src: '/img/devices/apple-mac-studio-2025.webp',
    alt: 'Apple Mac Studio (2025)',
  },
  'apple-macbook-air-11-2026': {
    src: '/img/devices/apple-macbook-air-11-2026.webp',
    alt: 'Apple MacBook Air (2026)',
  },
  'dell-poweredge-r7715': {
    src: '/img/devices/dell-poweredge-r7715.webp',
    alt: 'Dell PowerEdge R7715',
  },
  'dell-poweredge-xe7745': {
    src: '/img/devices/dell-poweredge-xe7745.webp',
    alt: 'Dell PowerEdge XE7745',
  },
  // An S2 whose firmware names it (the chassis rule below covers the rest).
  'onprem-ai-s2': {
    src: '/img/devices/onprem-ai-s2.webp',
    alt: 'onprem.ai S2 server',
  },
}

// Dell's 2U PowerEdge rack servers share one look: the R7 line (R750, R760xa,
// R7615, R7725, ...). A node reports the model from its DMI vendor and product
// name, so "Dell Inc." and "PowerEdge R7725" arrive as
// 'dell-inc-poweredge-r7725'. A model with an image of its own above keeps it.
const DELL_POWEREDGE_2U = /^dell(?:-inc)?-poweredge-r7\d/
const dellPowerEdge2uImage: DeviceImage = {
  src: '/img/devices/dell-poweredge-2u.webp',
  alt: 'Dell PowerEdge 2U server',
}

// Machines built on a standard motherboard, so their firmware names the board's
// maker, not the machine's. Each is recognized in two ways, the first that
// matches wins:
//   1. The display name the operator set on the node
//      (INFERENCE_NODE_HARDWARE_DISPLAY_NAME) contains every word listed. Never
//      wrong, and the way to name a machine the second rule cannot see.
//   2. The board is one the builder uses, with the GPUs it ships. A best guess:
//      another builder on the same board with the same GPUs gets this picture
//      too. Only the picture is wrong then, nothing else.
interface ChassisRule {
  image: DeviceImage
  displayNameWords: string[]
  // Canonical board model ids, as the node reports baseboard.model.
  boardModels: string[]
  // The GPUs the builder ships on that board: their model id (null for any) and
  // how many the machine has.
  gpuModel: string | null
  gpuCounts: number[]
}

const chassisRules: ChassisRule[] = [
  {
    image: { src: '/img/devices/onprem-ai-s2.webp', alt: 'onprem.ai S2 server' },
    displayNameWords: ['onprem.ai', 's2'],
    boardModels: ['proart-x870e-creator-wifi'],
    gpuModel: 'nvidia-rtx-pro-6000-blackwell',
    gpuCounts: [1, 2],
  },
  {
    image: { src: '/img/devices/comino-grando-server.webp', alt: 'Comino Grando server' },
    displayNameWords: ['comino', 'grando'],
    // The board of the comino-8x benchmark machine: ASRock Rack TURIND8X-2T/500W
    // (llm-hardware-bench, results/comino-8x-rtx6000/hosts/comino-8x.yaml).
    // Another board read on a Grando (cat /sys/class/dmi/id/board_name,
    // canonicalized) joins it here.
    boardModels: ['turind8x-2t-500w'],
    gpuModel: null,
    gpuCounts: [8],
  },
]

const chassisImageByDisplayName = (displayName: string): DeviceImage | null => {
  const name = displayName.toLowerCase()
  const rule = chassisRules.find(candidate => candidate.displayNameWords.every(word => name.includes(word)))
  return rule?.image ?? null
}

const chassisImageByBoard = (
  boardModel: string | null,
  computeDevices: ComputeDeviceIdentity[],
): DeviceImage | null => {
  if (boardModel === null) return null
  const gpus = computeDevices.filter(device => device.kind === 'gpu')
  const rule = chassisRules.find(candidate =>
    candidate.boardModels.includes(boardModel)
    && candidate.gpuCounts.includes(gpus.length)
    && (candidate.gpuModel === null || gpus.every(gpu => gpu.model === candidate.gpuModel)))
  return rule?.image ?? null
}

// A machine with H200 SXM modules is an HGX H200 system (4 or 8 GPUs on one
// board): its GPUs report the driver name "NVIDIA H200", where the PCIe card
// reports "NVIDIA H200 NVL". A machine whose own model has no picture shows
// this chassis; the GPU tiles keep the board's picture.
const HGX_H200_DRIVER_NAME = 'NVIDIA H200'
const hgxH200ServerImage: DeviceImage = {
  src: '/img/devices/nvidia-hgx-h200-server.webp',
  alt: 'NVIDIA HGX H200 server',
}

// A machine whose system model is unmapped shows this generic server.
export const defaultServerImage: DeviceImage = {
  src: '/img/devices/server-generic.png',
  alt: 'AI server',
}

// APU systems whose processor carries the graphics identify the machine by
// the processor family: a Ryzen AI Max node reports its CPU as, for example,
// 'amd-ryzen-ai-max-395-w-radeon-8060s'. Keys are processor-model prefixes.
const processorFamilyImages: Record<string, DeviceImage> = {
  'amd-ryzen-ai-max': {
    src: '/img/devices/amd-ryzen-ai-max.webp',
    alt: 'AMD Ryzen AI Max system',
  },
}

const computeDeviceModelImages: Record<string, DeviceImage> = {
  // Apple silicon nodes have no discrete accelerator to photograph, so these
  // cover the SoC itself and catch Macs whose system model is unmapped.
  'apple-m1': {
    src: '/img/devices/apple-m1.webp',
    alt: 'Apple M1',
  },
  'apple-m2': {
    src: '/img/devices/apple-m2.webp',
    alt: 'Apple M2',
  },
  'apple-m2-pro': {
    src: '/img/devices/apple-m2-pro.webp',
    alt: 'Apple M2 Pro',
  },
  'apple-m2-max': {
    src: '/img/devices/apple-m2-max.webp',
    alt: 'Apple M2 Max',
  },
  'apple-m3': {
    src: '/img/devices/apple-m3.webp',
    alt: 'Apple M3',
  },
  'apple-m3-pro': {
    src: '/img/devices/apple-m3-pro.webp',
    alt: 'Apple M3 Pro',
  },
  'apple-m3-max': {
    src: '/img/devices/apple-m3-max.webp',
    alt: 'Apple M3 Max',
  },
  'apple-m4': {
    src: '/img/devices/apple-m4.webp',
    alt: 'Apple M4',
  },
  'apple-m4-pro': {
    src: '/img/devices/apple-m4-pro.webp',
    alt: 'Apple M4 Pro',
  },
  'apple-m4-max': {
    src: '/img/devices/apple-m4-max.webp',
    alt: 'Apple M4 Max',
  },
  'nvidia-rtx-pro-6000-blackwell': {
    src: '/img/devices/nvidia-rtx-pro-6000-blackwell.webp',
    alt: 'NVIDIA RTX PRO 6000 Blackwell server',
  },
  'nvidia-gh200': {
    src: '/img/devices/nvidia-gh200.webp',
    alt: 'NVIDIA GH200 system',
  },
  'nvidia-h200': {
    src: '/img/devices/nvidia-h200.webp',
    alt: 'NVIDIA HGX H200',
  },
  'nvidia-h100': {
    src: '/img/devices/nvidia-h100.webp',
    alt: 'NVIDIA H100 system',
  },
  'nvidia-b200': {
    src: '/img/devices/nvidia-b200.webp',
    alt: 'NVIDIA B200 system',
  },
}

// One model id can cover GPUs that look different: the node reports the H200
// SXM module (on an HGX board) and the H200 NVL PCIe card both as
// 'nvidia-h200', because they run the same models. The driver's own name tells
// them apart, so a variant listed here takes its picture by that name. The
// H200 NVL card looks like the RTX PRO 6000 Blackwell Server Edition, and its
// picture is a copy of that one.
const computeDeviceDriverNameImages: Record<string, DeviceImage> = {
  'NVIDIA H200 NVL': {
    src: '/img/devices/nvidia-h200-nvl.webp',
    alt: 'NVIDIA H200 NVL PCIe card',
  },
}

// Apple names one silicon family across every tier: base, Pro, Max and Ultra.
// Only the base part has artwork in public/img/devices, so match the family
// stem rather than a fixed tier list and let any tier borrow the base image.
// A tier never borrows its caption: an M1 Pro tile must not read "Apple M1".
const APPLE_SILICON_FAMILY = /^(apple-m\d+)(?:-|$)/

export const imageForComputeDevice = (
  computeDevice: ComputeDeviceIdentity | undefined,
): DeviceImage | null => {
  const model = computeDevice?.model
  if (!model) return null

  const driverName = computeDevice.display_name
  const variantImage = driverName ? computeDeviceDriverNameImages[driverName] : undefined
  if (variantImage !== undefined) return variantImage

  const exactImage = computeDeviceModelImages[model]
  if (exactImage !== undefined) return exactImage

  const familyKey = APPLE_SILICON_FAMILY.exec(model)?.[1]
  const familyImage = familyKey === undefined ? undefined : computeDeviceModelImages[familyKey]
  if (familyImage === undefined) return null

  return {
    src: familyImage.src,
    alt: computeDevice.display_name ?? familyImage.alt,
  }
}

const imageForProcessorModel = (processorModel: string | null): DeviceImage | null => {
  if (processorModel === null) return null
  for (const [familyKey, image] of Object.entries(processorFamilyImages)) {
    if (processorModel === familyKey || processorModel.startsWith(`${familyKey}-`)) return image
  }
  return null
}

// The card's main image is the machine, never one of its GPUs: GPU artwork
// belongs on the GPU tiles, so an unmapped machine falls back to the generic
// server rather than borrowing an accelerator's picture.
export const deviceImageForNode = (node: InferenceNodeOverview): DeviceImage => {
  const inventory = node.hardware_inventory
  if (inventory === null || inventory === undefined) return defaultServerImage

  // A display name the operator set on the node takes precedence over every
  // value the firmware reports.
  const displayNameImage = chassisImageByDisplayName(inventory.system.display_name ?? '')
  if (displayNameImage !== null) return displayNameImage

  const systemModel = inventory.system.model
  if (systemModel !== null) {
    const systemImage = systemModelImages[systemModel]
    if (systemImage !== undefined) return systemImage
    if (DELL_POWEREDGE_2U.test(systemModel)) return dellPowerEdge2uImage
  }

  const computeDevices = Object.values(inventory.compute_devices_by_id)
  const boardImage = chassisImageByBoard(inventory.baseboard?.model ?? null, computeDevices)
  if (boardImage !== null) return boardImage

  if (computeDevices.some(device => device.display_name === HGX_H200_DRIVER_NAME)) {
    return hgxH200ServerImage
  }

  for (const processor of Object.values(inventory.processors_by_id)) {
    const processorImage = imageForProcessorModel(processor.model)
    if (processorImage !== null) return processorImage
  }
  return defaultServerImage
}
