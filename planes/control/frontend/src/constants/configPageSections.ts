import { Bug, FileKey, FlaskConical, HardDriveDownload, Library, Network, Settings2, ShieldCheck, Users } from 'lucide-vue-next'

// Anchor ids for deep-linkable sections of the config page.
//
// Other pages link to a config section via `{ name: RouteNames.Config, hash: '#<id>' }`.
// ConfigPage resolves the hash on mount and scrolls the matching element into
// view (the router has no scrollBehavior). Keeping the ids here means the link
// source and the target element cannot drift apart.

export const ConfigPageSectionIds = {
  Certificates: 'certificates',
} as const

// The tabs of the config page, in order: the settings grouped the way an operator
// looks for them. The open tab is in the path (`/config/<value>`); General is `/config`.
export const CONFIG_PAGE_TABS = [
  { value: 'general', label: 'General', icon: Settings2 },
  { value: 'access', label: 'Access', icon: Users },
  { value: 'network', label: 'Network', icon: Network },
  { value: 'security', label: 'Security', icon: ShieldCheck },
  { value: 'catalogs', label: 'Catalogs', icon: Library },
  { value: 'providers', label: 'Providers', icon: HardDriveDownload },
  { value: 'env-files', label: 'Env files', icon: FileKey },
  { value: 'diagnostics', label: 'Diagnostics', icon: Bug },
  { value: 'beta-features', label: 'Beta features', icon: FlaskConical },
] as const

export type ConfigPageTab = (typeof CONFIG_PAGE_TABS)[number]['value']

export function isConfigPageTab(value: unknown): value is ConfigPageTab {
  return CONFIG_PAGE_TABS.some(tab => tab.value === value)
}

/** The tab that holds a deep-linkable section. */
const SECTION_TABS: Record<string, ConfigPageTab> = {
  [ConfigPageSectionIds.Certificates]: 'security',
}

export function configPageTabOfSection(sectionId: string): ConfigPageTab | null {
  return SECTION_TABS[sectionId] ?? null
}
