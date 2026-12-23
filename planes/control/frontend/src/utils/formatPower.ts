/**
 * Power and energy, always in kW and kWh so that figures compare at a glance.
 *
 * Digit rules as in `formatSize`: 12 kW, 1.2 kW. Below 1 kW two decimals (0.18 kW): one
 * GPU draws a fraction of a kilowatt.
 */
function formatKilo(value: number, unit: string): string {
  const kilo = value / 1000
  if (kilo > 0 && kilo < 0.01) return `<0.01 ${unit}`
  if (kilo >= 9.95) return `${Math.round(kilo)} ${unit}`
  if (kilo >= 0.995) return `${kilo.toFixed(1)} ${unit}`
  return kilo === 0 ? `0 ${unit}` : `${kilo.toFixed(2)} ${unit}`
}

export function formatKilowatts(watts: number): string {
  return formatKilo(watts, 'kW')
}

export function formatKilowattHours(wattHours: number): string {
  return formatKilo(wattHours, 'kWh')
}
