<template>
  <div class="space-y-6">
    <div class="flex items-center gap-2">
      <Settings class="h-[22px] w-[22px] text-muted-foreground" />
      <h1 class="text-2xl font-semibold">Configuration</h1>
    </div>

    <!-- The settings grouped the way an operator looks for them. The open tab is in
         the URL (?tab=), so a refresh or a shared link opens the same one, and a
         "#section" link opens the tab that holds it. -->
    <Tabs v-model="activeTab" class="space-y-4">
      <TabsList data-testid="config-tabs">
        <TabsTrigger
          v-for="tab in CONFIG_PAGE_TABS"
          :key="tab.value"
          :value="tab.value"
          :data-testid="`config-tab-${tab.value}`"
        >
          <component :is="tab.icon" class="mr-1.5 h-4 w-4" />
          {{ tab.label }}
        </TabsTrigger>
      </TabsList>

      <!-- General: what this installation is -- its license and its clock -- and how
           this browser draws the page. -->
      <TabsContent value="general" data-testid="config-tab-panel-general">
        <div class="grid grid-cols-2 gap-4 items-start">
          <div class="flex flex-col gap-4">
            <!-- Appearance: kept in this browser, not on the control plane; the card says
                 so, so it never reads as a setting of the installation. -->
            <Card data-testid="card-appearance">
              <CardHeader>
                <CardTitle class="flex items-center gap-2">
                  <SunMoon class="h-5 w-5" />
                  Appearance
                </CardTitle>
                <p class="text-sm text-muted-foreground">
                  Applies to this browser only.
                </p>
              </CardHeader>
              <CardContent>
                <div class="flex items-center justify-between">
                  <Label for="dark-mode">Dark mode</Label>
                  <Switch
                    id="dark-mode"
                    :model-value="isDark"
                    data-testid="appearance-dark-mode"
                    @update:model-value="toggleTheme"
                  />
                </div>
              </CardContent>
            </Card>

            <!-- License Key -->
            <Card>
              <CardHeader>
                <CardTitle class="flex items-center gap-2">
                  <KeyRound class="h-5 w-5" />
                  License Key
                  <span class="text-xs font-normal text-muted-foreground">(optional)</span>
                </CardTitle>
                <p class="text-sm text-muted-foreground" data-testid="license-key-purpose">
                  Public models download without a license key. A key adds the models
                  reserved for your organization and records your downloads under your
                  name. Contact the vendor to obtain one.
                </p>
              </CardHeader>
              <CardContent class="space-y-4">
                <div v-if="loadingLicenseKey" class="flex items-center gap-2 text-sm text-muted-foreground">
                  <Loader2 class="h-4 w-4 animate-spin" /> Loading...
                </div>
                <template v-else-if="licenseKeyConfig">
                  <div class="space-y-4">
                    <div class="space-y-2">
                      <div class="flex items-center justify-between">
                        <Label for="license-key">License Key</Label>
                        <span
                          class="inline-flex items-center gap-1 text-xs font-medium"
                          :class="licenseKeyConfig.configured
                            ? 'text-primary'
                            : 'text-muted-foreground'"
                        >
                          <Check v-if="licenseKeyConfig.configured" class="h-3 w-3" />
                          <X v-else class="h-3 w-3" />
                          {{ licenseKeyConfig.configured ? 'Configured' : 'Not configured' }}
                        </span>
                      </div>
                      <Input
                        id="license-key"
                        v-model="licenseKeyInput"
                        type="password"
                        placeholder="ONPRM-XXXXX-XXXXX-XXXXX-XXXXX-XXXXX"
                      />
                    </div>
                  </div>

                  <div class="flex justify-end gap-2">
                    <Button
                      v-if="licenseKeyConfig.configured"
                      variant="outline"
                      @click="clearLicenseKey"
                      :disabled="clearingLicenseKey"
                    >
                      <Loader2 v-if="clearingLicenseKey" class="h-4 w-4 mr-2 animate-spin" />
                      Clear Key
                    </Button>
                    <Button
                      @click="saveLicenseKey"
                      :disabled="savingLicenseKey || !licenseKeyInput.trim()"
                    >
                      <Loader2 v-if="savingLicenseKey" class="h-4 w-4 mr-2 animate-spin" />
                      Save Key
                    </Button>
                  </div>
                </template>
              </CardContent>
            </Card>
          </div>
          <div class="flex flex-col gap-4">
            <!-- System -->
            <Card>
              <CardHeader>
                <CardTitle class="flex items-center gap-2">
                  <Cpu class="h-5 w-5" />
                  System
                </CardTitle>
                <p class="text-sm text-muted-foreground">
                  Timezone used by the control plane.
                </p>
              </CardHeader>
              <CardContent class="space-y-4">
                <div v-if="loadingSystem" class="flex items-center gap-2 text-sm text-muted-foreground">
                  <Loader2 class="h-4 w-4 animate-spin" /> Loading...
                </div>
                <template v-else-if="systemConfig">
                  <div class="space-y-2">
                    <Label for="timezone">Timezone</Label>
                    <Input id="timezone" v-model="systemConfig.timezone" placeholder="e.g. Europe/Zurich" />
                    <p class="text-xs text-muted-foreground">Use an IANA timezone such as Europe/Zurich.</p>
                  </div>
                  <div class="flex justify-end">
                    <Button @click="saveSystemConfig" :disabled="savingSystem">
                      <Loader2 v-if="savingSystem" class="h-4 w-4 mr-2 animate-spin" />
                      Save Timezone
                    </Button>
                  </div>
                </template>
              </CardContent>
            </Card>
          </div>
        </div>
      </TabsContent>

      <!-- Access: who can sign in, and how. -->
      <TabsContent value="access" data-testid="config-tab-panel-access">
        <div class="grid grid-cols-2 gap-4 items-start">
          <div class="flex flex-col gap-4">
            <UsersCard />
          </div>
          <div class="flex flex-col gap-4">
            <SingleSignOnCard />
          </div>
        </div>
      </TabsContent>

      <!-- Network: the addresses clients and inference nodes reach this control
           plane on. -->
      <TabsContent value="network" data-testid="config-tab-panel-network">
        <div class="grid grid-cols-2 gap-4 items-start">
          <div class="flex flex-col gap-4">
            <!-- API Gateway endpoints -->
            <Card>
              <CardHeader>
                <CardTitle class="flex items-center gap-2">
                  <Globe class="h-5 w-5" />
                  API Gateway endpoints
                </CardTitle>
                <p class="text-sm text-muted-foreground">
                  The base URLs clients use to reach the API gateway, shown on the APIs page
                  and in its code examples.
                </p>
              </CardHeader>
              <CardContent class="space-y-4">
                <div v-if="!apiGatewayEndpointsArrived" class="flex items-center gap-2 text-sm text-muted-foreground">
                  <Loader2 class="h-4 w-4 animate-spin" /> Loading...
                </div>
                <div
                  v-else-if="apiGatewayEndpointsError"
                  class="rounded-lg border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
                >
                  {{ apiGatewayEndpointsError }}
                </div>
                <template v-else>
                  <div class="space-y-2">
                    <div class="flex items-center justify-between">
                      <Label for="api-gateway-lan-base-url">LAN URL</Label>
                      <label
                        for="api-gateway-lan-detect-automatically"
                        class="flex cursor-pointer items-center gap-2 text-xs font-medium text-muted-foreground"
                      >
                        <input
                          id="api-gateway-lan-detect-automatically"
                          v-model="apiGatewayLanDetectsAutomatically"
                          type="checkbox"
                          class="h-3.5 w-3.5"
                        />
                        Detect automatically
                      </label>
                    </div>
                    <template v-if="apiGatewayLanDetectsAutomatically">
                      <div
                        v-if="lanUrlDetection?.status === 'detected'"
                        class="flex h-9 items-center gap-2 rounded-md border bg-muted pl-3 pr-1"
                      >
                        <code class="flex-1 text-xs">{{ lanUrlDetection.base_url }}</code>
                        <Button
                          variant="ghost"
                          size="icon"
                          class="h-7 w-7 shrink-0"
                          title="Copy detected LAN URL"
                          @click="copyToClipboard(lanUrlDetection.base_url, 'LAN URL copied')"
                        >
                          <Copy class="h-3.5 w-3.5" />
                        </Button>
                      </div>
                      <p
                        v-if="lanUrlDetection?.status === 'detected'"
                        class="flex items-center gap-1.5 text-xs text-muted-foreground"
                      >
                        <Check class="h-3.5 w-3.5 text-emerald-600" />
                        Verified: the API gateway answered from your network.
                      </p>
                      <div
                        v-else-if="lanUrlDetection?.status === 'unavailable'"
                        class="rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 text-xs text-amber-700 dark:text-amber-400"
                      >
                        {{ lanUrlDetection.reason }}
                      </div>
                      <p v-else class="text-xs text-muted-foreground">
                        For clients on the same network as the API gateway. Detected from this
                        machine's network address, and verified against the API gateway.
                      </p>
                    </template>
                    <template v-else>
                      <Input
                        id="api-gateway-lan-base-url"
                        v-model="apiGatewayLanBaseUrlInput"
                        placeholder="https://192.168.1.20"
                      />
                      <p class="text-xs text-muted-foreground">
                        For clients on the same network as the API gateway.
                      </p>
                    </template>
                  </div>
                  <div class="space-y-2">
                    <Label for="api-gateway-public-base-url">Public URL</Label>
                    <Input
                      id="api-gateway-public-base-url"
                      v-model="apiGatewayPublicBaseUrlInput"
                      placeholder="https://api.example.com"
                    />
                    <p class="text-xs text-muted-foreground">
                      For clients outside your network. Configure DNS, TLS, and routing
                      outside the control plane.
                    </p>
                  </div>
                  <div class="flex justify-end">
                    <Button @click="saveApiGatewayEndpoints" :disabled="savingApiGatewayEndpoints">
                      <Loader2 v-if="savingApiGatewayEndpoints" class="h-4 w-4 mr-2 animate-spin" />
                      Save endpoints
                    </Button>
                  </div>
                </template>
              </CardContent>
            </Card>
          </div>
          <div class="flex flex-col gap-4">
            <InferenceNodeEndpointsCard />
            <OutboundProxyCard />
            <ReplicaRemovalSettingsCard />
            <ApiGatewayRetrySettingsCard />
          </div>
        </div>
      </TabsContent>

      <!-- Catalogs: where the deploy profiles of the model catalog come from. -->
      <TabsContent value="catalogs" data-testid="config-tab-panel-catalogs">
        <ModelCatalogsSettings />
      </TabsContent>

      <TabsContent value="providers" data-testid="config-tab-panel-providers">
        <ModelWeightProvidersSettings />
      </TabsContent>

      <!-- Env files: the encrypted, versioned files a model's containers read their
           environment from. -->
      <TabsContent value="env-files" data-testid="config-tab-panel-env-files">
        <EnvFilesSettings />
      </TabsContent>

      <!-- Security: the root CA and every certificate it signed. -->
      <TabsContent value="security" data-testid="config-tab-panel-security">
        <CertificatesCard />
      </TabsContent>

      <!-- Diagnostics: what the control plane keeps for finding out what went
           wrong. -->
      <TabsContent value="diagnostics" data-testid="config-tab-panel-diagnostics">
        <div class="grid grid-cols-2 gap-4 items-start">
          <div class="flex flex-col gap-4">
            <ErrorReportSettingsCard />
          </div>
          <div class="flex flex-col gap-4">
            <TestRequestFailureSettingsCard />
          </div>
        </div>
        <div class="mt-4">
          <ErrorTracePolicyCard />
        </div>
      </TabsContent>

      <!-- Beta features: features still being built, each switched on and off on its
           own. -->
      <TabsContent value="beta-features" data-testid="config-tab-panel-beta-features">
        <div class="grid grid-cols-2 gap-4 items-start">
          <div class="flex flex-col gap-4">
            <BetaFeaturesCard />
          </div>
        </div>
      </TabsContent>
    </Tabs>

  </div>
</template>

<script setup lang="ts">
import { computed, ref, nextTick, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import axios from 'axios'
import { toast } from 'vue-sonner'
import { showApiError } from '@/utils/error'
import { copyToClipboard } from '@/utils/clipboard'
import {
  useApiGatewayEndpoints,
  type ApiGatewayLanBaseUrlMode,
} from '@/composables/useApiGatewayEndpoints'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import {
  CONFIG_PAGE_TABS,
  configPageTabOfSection,
  isConfigPageTab,
  type ConfigPageTab,
} from '@/constants/configPageSections'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import ErrorReportSettingsCard from '@/components/ErrorReportSettingsCard.vue'
import ErrorTracePolicyCard from '@/components/ErrorTracePolicyCard.vue'
import BetaFeaturesCard from '@/components/BetaFeaturesCard.vue'
import InferenceNodeEndpointsCard from '@/components/InferenceNodeEndpointsCard.vue'
import OutboundProxyCard from '@/components/OutboundProxyCard.vue'
import ReplicaRemovalSettingsCard from '@/components/ReplicaRemovalSettingsCard.vue'
import ApiGatewayRetrySettingsCard from '@/components/ApiGatewayRetrySettingsCard.vue'
import TestRequestFailureSettingsCard from '@/components/TestRequestFailureSettingsCard.vue'
import UsersCard from '@/components/UsersCard.vue'
import SingleSignOnCard from '@/components/SingleSignOnCard.vue'
import CertificatesCard from '@/components/CertificatesCard.vue'
import ModelCatalogsSettings from '@/components/ModelCatalogsSettings.vue'
import { RouteNames } from '@/router/route-names'
import ModelWeightProvidersSettings from '@/components/ModelWeightProvidersSettings.vue'
import EnvFilesSettings from '@/components/EnvFilesSettings.vue'
import { Switch } from '@/components/ui/switch'
import { useTheme } from '@/composables/useTheme'
import {
  Settings,
  Globe,
  Cpu,
  Loader2,
  Check,
  X,
  Copy,
  KeyRound,
  SunMoon,
} from 'lucide-vue-next'

// --- Types matching backend Pydantic models ---

interface SystemConfig {
  timezone: string
  /** The release suffix the software-update offer names: "rc" offers the
   * newest candidate, empty offers the stable alone. */
  software_update_channel: string
}

/** The stored API gateway endpoints, as PUT /api/config/api-gateway-endpoints answers. */
interface ApiGatewayEndpointsConfig {
  api_gateway_public_base_url: string | null
  api_gateway_lan_base_url: string | null
  api_gateway_lan_base_url_mode: ApiGatewayLanBaseUrlMode
}

/**
 * The body of that PUT from this page: the mode always, and the LAN URL only in
 * manual mode -- in automatic mode nothing is stored; the control plane detects it.
 */
interface ApiGatewayEndpointsUpdate {
  api_gateway_public_base_url: string | null
  api_gateway_lan_base_url_mode: ApiGatewayLanBaseUrlMode
  api_gateway_lan_base_url?: string | null
}


// --- State ---

const route = useRoute()
const router = useRouter()
/** This browser's light or dark theme, switched from the Appearance card. */
const { isDark, toggleTheme } = useTheme()

/** The open tab, kept in the path (/config/catalogs); General at /config. Each tab is
 * its own history entry, so the browser's back button returns to the tab before. */
const activeTab = computed<ConfigPageTab>({
  get: () => {
    const requested = route.params.tab
    return isConfigPageTab(requested) ? requested : 'general'
  },
  set: (tab) => {
    void router.push({ name: RouteNames.Config, params: { tab: tab === 'general' ? '' : tab }, query: route.query })
  },
})

const systemConfig = ref<SystemConfig | null>(null)

const loadingSystem = ref(false)

const savingSystem = ref(false)
const apiGatewayPublicBaseUrlInput = ref('')
const apiGatewayLanBaseUrlInput = ref('')
const apiGatewayLanDetectsAutomatically = ref(true)
const savingApiGatewayEndpoints = ref(false)

// The endpoints card reads the same shared view every page reads: one fetch and
// one detection verdict per browser page load, reloaded after this page saves.
const {
  endpoints: apiGatewayEndpoints,
  publicBaseUrl: apiGatewayPublicBaseUrl,
  lanBaseUrlMode: apiGatewayLanBaseUrlMode,
  lanUrlDetection,
  error: apiGatewayEndpointsError,
  refresh: refreshApiGatewayEndpoints,
  reload: reloadApiGatewayEndpoints,
} = useApiGatewayEndpoints()

const apiGatewayEndpointsArrived = computed(
  () => apiGatewayEndpoints.value !== null || apiGatewayEndpointsError.value !== null,
)

// License Key
interface LicenseKeyConfig {
  configured: boolean
}
const licenseKeyConfig = ref<LicenseKeyConfig | null>(null)
const loadingLicenseKey = ref(false)
const savingLicenseKey = ref(false)
const clearingLicenseKey = ref(false)
const licenseKeyInput = ref('')

// --- Config API calls ---

async function loadSystemConfig() {
  loadingSystem.value = true
  try {
    const response = await axios.get<SystemConfig>('/api/config/system')
    systemConfig.value = response.data
  } catch (error) {
    toast.error('Failed to load system config')
    console.error('Failed to load system config:', error)
  } finally {
    loadingSystem.value = false
  }
}

async function saveSystemConfig() {
  if (!systemConfig.value) return
  savingSystem.value = true
  try {
    const response = await axios.put<SystemConfig>('/api/config/system', {
      timezone: systemConfig.value.timezone,
      // The update channel is set in the Control plane software card; this card
      // sends back the value it read, unchanged.
      software_update_channel: systemConfig.value.software_update_channel,
    })
    systemConfig.value = response.data
    toast.success('Timezone saved.')
  } catch (error: unknown) {
    showApiError(error, 'Failed to save system settings')
    console.error('Failed to save system settings:', error)
  } finally {
    savingSystem.value = false
  }
}

async function loadApiGatewayEndpoints() {
  await refreshApiGatewayEndpoints()
  syncApiGatewayEndpointInputs()
}

/** Local input state follows the shared view, never the other way around. */
function syncApiGatewayEndpointInputs() {
  apiGatewayPublicBaseUrlInput.value = apiGatewayPublicBaseUrl.value ?? ''
  apiGatewayLanBaseUrlInput.value =
    apiGatewayEndpoints.value?.api_gateway_lan_base_url ?? ''
  apiGatewayLanDetectsAutomatically.value = apiGatewayLanBaseUrlMode.value === 'automatic'
}

async function saveApiGatewayEndpoints() {
  savingApiGatewayEndpoints.value = true
  try {
    const update: ApiGatewayEndpointsUpdate = {
      api_gateway_public_base_url: apiGatewayPublicBaseUrlInput.value.trim() || null,
      api_gateway_lan_base_url_mode: apiGatewayLanDetectsAutomatically.value
        ? 'automatic'
        : 'manual',
    }
    if (!apiGatewayLanDetectsAutomatically.value) {
      update.api_gateway_lan_base_url = apiGatewayLanBaseUrlInput.value.trim() || null
    }
    await axios.put<ApiGatewayEndpointsConfig>('/api/config/api-gateway-endpoints', update)
    // Reload through the shared view rather than trusting the echo: a mode
    // switch must re-run detection, which only the shared reader does.
    await reloadApiGatewayEndpoints()
    syncApiGatewayEndpointInputs()
    toast.success('API gateway endpoints saved.')
  } catch (error: unknown) {
    showApiError(error, 'Failed to save the API gateway endpoints')
  } finally {
    savingApiGatewayEndpoints.value = false
  }
}

// --- License Key ---

async function loadLicenseKeyConfig() {
  loadingLicenseKey.value = true
  try {
    const response = await axios.get<LicenseKeyConfig>('/api/config/license-key')
    licenseKeyConfig.value = response.data
  } catch (error: unknown) {
    toast.error('Failed to load license key status')
    console.error('Failed to load license key status:', error)
  } finally {
    loadingLicenseKey.value = false
  }
}

async function saveLicenseKey() {
  const key = licenseKeyInput.value.trim()
  if (!key) return
  savingLicenseKey.value = true
  try {
    const response = await axios.put<LicenseKeyConfig>('/api/config/license-key', { license_key: key })
    licenseKeyConfig.value = response.data
    licenseKeyInput.value = ''
    toast.success('License key saved (encrypted).')
  } catch (error: unknown) {
    showApiError(error, 'Failed to save license key')
    console.error('Failed to save license key:', error)
  } finally {
    savingLicenseKey.value = false
  }
}

async function clearLicenseKey() {
  clearingLicenseKey.value = true
  try {
    const response = await axios.delete<LicenseKeyConfig>('/api/config/license-key')
    licenseKeyConfig.value = response.data
    licenseKeyInput.value = ''
    toast.success('License key cleared.')
  } catch (error: unknown) {
    showApiError(error, 'Failed to clear license key')
    console.error('Failed to clear license key:', error)
  } finally {
    clearingLicenseKey.value = false
  }
}

// --- Lifecycle ---

onMounted(() => {
  loadSystemConfig()
  loadApiGatewayEndpoints()
  loadLicenseKeyConfig()
  scrollToHashSection()
})

// The router has no scrollBehavior, so a "#section" deep link (e.g. the gear
// icons on the downloads page) has to be resolved here: open the tab that holds
// the section, then scroll to it once its cards rendered.
async function scrollToHashSection() {
  const sectionId = route.hash.replace(/^#/, '')
  if (!sectionId) return
  const tab = configPageTabOfSection(sectionId)
  if (tab !== null && tab !== activeTab.value) {
    await router.replace({
      name: RouteNames.Config,
      params: { tab: tab === 'general' ? '' : tab },
      query: route.query,
      hash: route.hash,
    })
  }
  await nextTick()
  document.getElementById(sectionId)?.scrollIntoView({ behavior: 'smooth', block: 'start' })
}
</script>
