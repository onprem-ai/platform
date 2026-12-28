<template>
  <!-- Configuration → Env files: a tab of the Configuration page, not a page of its own.
       A section heading like the Catalogs tab's; what env files are is one click away
       behind the info icon. -->
  <div class="flex flex-col gap-4" data-testid="env-files-settings">
    <header class="flex flex-wrap items-center justify-between gap-4">
      <div class="flex items-center gap-2">
        <h2 class="text-xl font-semibold">Env files</h2>
        <InfoHint :text="ENV_FILES_INFO" data-testid="env-files-info" />
      </div>
      <Button v-if="auth.can('env-files:write')" variant="outline" size="sm" class="gap-1.5 text-xs" data-testid="create-env-file" @click="openCreateDialog">
        <Plus class="h-4 w-4" />
        Create env file
      </Button>
    </header>

    <ApiFailureMessage
      v-if="loadError !== null"
      :failure="loadError"
      data-testid="env-files-error"
      class="select-text whitespace-pre-wrap break-words rounded-md border border-destructive/50 bg-destructive/10 p-3 text-sm text-destructive"
    />

    <p v-if="envFiles === null && loadError === null" class="text-sm text-muted-foreground">
      Loading env files…
    </p>

    <p
      v-else-if="envFiles !== null && envFiles.length === 0"
      data-testid="env-files-empty"
      class="text-sm text-muted-foreground"
    >
      No env file exists yet.
      <template v-if="auth.can('env-files:write')">Create one with the button above.</template>
      <template v-else>An administrator creates them.</template>
    </p>

    <div
      v-for="envFile in envFiles ?? []"
      :key="envFile.env_file_id"
      :data-testid="`env-file-${envFile.env_file_name}`"
      class="flex flex-col gap-2 rounded-md border p-4"
    >
      <div class="flex flex-wrap items-center gap-2">
        <span class="font-mono font-medium">{{ envFile.env_file_name }}</span>
        <Badge variant="outline" class="text-[10px]" :data-testid="`env-file-usage-${envFile.env_file_name}`">
          {{ ENV_FILE_USAGE_LABELS[envFile.env_file_usage] }}
        </Badge>
        <span class="text-xs text-muted-foreground">
          created {{ formatTimestamp(envFile.created_at) }}
          <template v-if="envFile.created_by_username !== null">by {{ envFile.created_by_username }}</template>
        </span>
        <div v-if="auth.can('env-files:write')" class="ml-auto inline-flex gap-2">
          <Button
            variant="outline"
            size="sm"
            :data-testid="`env-file-edit-${envFile.env_file_name}`"
            @click="openEditDialog(envFile)"
          >Save new version</Button>
          <Button
            variant="outline"
            size="sm"
            :data-testid="`env-file-rename-${envFile.env_file_name}`"
            @click="openRenameDialog(envFile)"
          >Rename</Button>
        </div>
      </div>

      <!-- A table on the page by itself: the card look (style.css `.surface`). -->
      <div class="surface overflow-x-auto">
        <Table>
          <TableHeader>
            <TableRow>
              <TableHead>Version</TableHead>
              <TableHead>{{ envFile.env_file_usage === 'mounted' ? 'Content' : 'Variables' }}</TableHead>
              <TableHead>SHA-256</TableHead>
              <TableHead>Saved</TableHead>
              <TableHead>Replicas running it</TableHead>
              <TableHead v-if="auth.can('env-files:write')" class="text-right">Actions</TableHead>
            </TableRow>
          </TableHeader>
          <TableBody>
            <TableRow
              v-for="version in [...envFile.env_file_versions].reverse()"
              :key="version.env_file_version_id"
              :data-testid="`env-file-version-${envFile.env_file_name}-${version.env_file_version_number}`"
            >
              <TableCell class="whitespace-nowrap text-sm">
                {{ version.env_file_version_number }}
                <Badge
                  v-if="version.deleted_at !== null"
                  variant="outline"
                  class="ml-1 border-destructive/50 text-[10px] text-destructive"
                >deleted</Badge>
                <Badge
                  v-else-if="version === newestEnvFileVersion(envFile)"
                  variant="outline"
                  class="ml-1 text-[10px]"
                >newest</Badge>
              </TableCell>
              <TableCell class="max-w-[24rem] text-xs">
                <span v-if="version.deleted_at !== null" class="text-muted-foreground">
                  deleted {{ formatTimestamp(version.deleted_at) }}
                  <template v-if="version.deleted_by_username !== null">by {{ version.deleted_by_username }}</template>
                </span>
                <span v-else-if="envFile.env_file_usage === 'mounted'" class="text-muted-foreground">
                  {{ version.env_file_size_bytes }} bytes, not read as variables
                </span>
                <span v-else-if="version.env_file_variable_names.length === 0" class="text-muted-foreground">
                  none
                </span>
                <span v-else class="break-words font-mono">{{ version.env_file_variable_names.join(', ') }}</span>
              </TableCell>
              <TableCell class="font-mono text-xs" :title="version.env_file_sha256">
                {{ version.env_file_sha256.slice(0, 12) }}
              </TableCell>
              <TableCell class="whitespace-nowrap text-xs">
                {{ formatTimestamp(version.created_at) }}
                <template v-if="version.created_by_username !== null">by {{ version.created_by_username }}</template>
              </TableCell>
              <TableCell class="text-xs">
                {{ version.pinned_by_inference_service_replica_ids.length }}
              </TableCell>
              <TableCell v-if="auth.can('env-files:write')" class="text-right">
                <div v-if="version.deleted_at === null" class="inline-flex gap-2">
                  <Button
                    variant="outline"
                    size="sm"
                    :disabled="!auth.can('env-files:reveal')"
                    :title="auth.can('env-files:reveal') ? undefined : 'Showing the values needs the permission env-files:reveal (the Administrator role).'"
                    :data-testid="`env-file-reveal-${envFile.env_file_name}-${version.env_file_version_number}`"
                    @click="reveal(version)"
                  >
                    <Eye class="h-4 w-4" />
                    Reveal
                  </Button>
                  <Button
                    variant="outline"
                    size="sm"
                    class="text-destructive"
                    :data-testid="`env-file-delete-${envFile.env_file_name}-${version.env_file_version_number}`"
                    @click="deleteVersion(envFile, version)"
                  >Delete</Button>
                </div>
              </TableCell>
            </TableRow>
          </TableBody>
        </Table>
      </div>
    </div>

    <!-- Create and save-a-new-version share one editor: both send a whole env file. -->
    <Dialog v-model:open="editorOpen">
      <DialogContent class="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>
            {{ editedEnvFile === null ? 'Create an env file' : `Save a new version of ${editedEnvFile.env_file_name}` }}
          </DialogTitle>
          <DialogDescription v-if="editedEnvFile === null">
            The name is the filename the model's containers see, extension included. The
            usage decides how the containers use it, and cannot change later.
          </DialogDescription>
          <DialogDescription v-else>
            Saving creates version {{ editedBasedOnVersionNumber + 1 }}; earlier versions stay
            unchanged. Running replicas keep the version they run with until they are
            restarted or redeployed.
          </DialogDescription>
        </DialogHeader>
        <form class="flex flex-col gap-4" @submit.prevent="submitEditor">
          <label v-if="editedEnvFile === null" class="flex flex-col gap-1 text-sm">
            Filename
            <Input v-model="editorEnvFileName" data-testid="env-file-name-input" placeholder="inference-secrets.env" required />
            <span class="text-xs text-muted-foreground">
              Letters, digits, dots, hyphens and underscores, at most 128 characters, with the
              extension you need, such as <code>engine.env</code> or <code>hf-token.txt</code>.
            </span>
          </label>
          <fieldset v-if="editedEnvFile === null" class="flex flex-col gap-2 text-sm" data-testid="env-file-usage-input">
            <legend class="mb-1">Usage</legend>
            <label v-for="usage in ENV_FILE_USAGES" :key="usage" class="flex items-start gap-2">
              <input
                v-model="editorEnvFileUsage"
                type="radio"
                name="env-file-usage"
                :value="usage"
                class="mt-1"
                :data-testid="`env-file-usage-${usage}`"
              >
              <span class="flex flex-col">
                <span>{{ ENV_FILE_USAGE_LABELS[usage] }}</span>
                <span class="text-xs text-muted-foreground">{{ ENV_FILE_USAGE_DESCRIPTIONS[usage] }}</span>
              </span>
            </label>
          </fieldset>
          <div class="flex flex-col gap-1 text-sm">
            <div class="flex items-center justify-between gap-2">
              <span>{{ editorUsage === 'mounted' ? 'Content' : 'Variables' }}</span>
              <Button
                v-if="editedEnvFile !== null && editedNewestVersion !== null && editedNewestVersion.deleted_at === null"
                type="button"
                variant="outline"
                size="sm"
                data-testid="env-file-load-newest"
                :disabled="editorPending"
                @click="loadNewestVersionText"
              >
                <Eye class="h-4 w-4" />
                Start from version {{ editedNewestVersion.env_file_version_number }}
              </Button>
            </div>
            <Textarea
              v-model="editorEnvFileText"
              data-testid="env-file-text-input"
              :aria-label="editorUsage === 'mounted' ? 'Content' : 'Variables'"
              class="min-h-[12rem] font-mono text-xs"
              spellcheck="false"
              autocomplete="off"
            />
            <span v-if="editedEnvFile !== null" class="text-xs text-muted-foreground">
              Starting from the current version reveals its values and is recorded in the
              audit log.
            </span>
          </div>
          <ApiFailureMessage
            v-if="editorError !== null"
            :failure="editorError"
            data-testid="env-file-editor-error"
            class="select-text whitespace-pre-wrap break-words text-sm text-destructive"
          />
          <DialogFooter>
            <Button type="button" variant="outline" @click="editorOpen = false">Cancel</Button>
            <Button type="submit" data-testid="env-file-editor-submit" :disabled="editorPending">
              {{ editorPending ? 'Saving…' : 'Save' }}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>

    <Dialog v-model:open="renameOpen">
      <DialogContent class="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>Rename {{ renamedEnvFile === null ? '' : renamedEnvFile.env_file_name }}</DialogTitle>
          <DialogDescription>
            The new name applies to the next deploy or restart. Running replicas keep the
            filename they were deployed with until then.
          </DialogDescription>
        </DialogHeader>
        <form class="flex flex-col gap-4" @submit.prevent="submitRename">
          <label class="flex flex-col gap-1 text-sm">
            Filename
            <Input v-model="renameEnvFileName" data-testid="env-file-rename-input" required />
          </label>
          <ApiFailureMessage
            v-if="renameError !== null"
            :failure="renameError"
            data-testid="env-file-rename-error"
            class="select-text whitespace-pre-wrap break-words text-sm text-destructive"
          />
          <DialogFooter>
            <Button type="button" variant="outline" @click="renameOpen = false">Cancel</Button>
            <Button type="submit" data-testid="env-file-rename-submit" :disabled="renamePending">
              {{ renamePending ? 'Renaming…' : 'Rename' }}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>

    <!-- The revealed text lives only in this dialog's state and is dropped when it closes. -->
    <Dialog :open="revealed !== null" @update:open="(open: boolean) => { if (!open) revealed = null }">
      <DialogContent v-if="revealed !== null" class="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>
            {{ revealed.env_file_name }}, version {{ revealed.env_file_version_number }}
          </DialogTitle>
          <DialogDescription>
            This reveal is recorded in the audit log. SHA-256 {{ revealed.env_file_sha256 }}
          </DialogDescription>
        </DialogHeader>
        <pre
          data-testid="env-file-revealed-text"
          class="max-h-[50vh] select-text overflow-auto whitespace-pre-wrap break-all rounded-md border bg-muted/40 p-3 font-mono text-xs"
        >{{ revealed.env_file_text }}</pre>
        <DialogFooter>
          <Button variant="outline" @click="copyToClipboard(revealed.env_file_text)">Copy</Button>
          <Button @click="revealed = null">Close</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>
</template>

<script setup lang="ts">
/**
 * Configuration → Env files: every env file with every version, never a value.
 *
 * Any signed-in operator sees which env files exist, the variables each version
 * defines, and how many replicas run with it; that is diagnosis. Creating, saving a
 * new version, renaming, revealing and deleting a version are administrator acts,
 * each recorded in the audit log by the control plane. Deleting a version is the way
 * out for a leaked secret: its values are gone for good, and a replica that runs with
 * it shows it as removed.
 */
import { computed, onMounted, ref } from 'vue'
import { Eye, Plus } from 'lucide-vue-next'
import InfoHint from '@/components/InfoHint.vue'

import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { Textarea } from '@/components/ui/textarea'
import { useAuthStore } from '@/stores/auth'
import { copyToClipboard } from '@/utils/clipboard'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import { apiFailureOf, localFailure, type ApiFailure } from '@/utils/error'
import {
  ENV_FILE_NAME_PATTERN,
  createEnvFile,
  createEnvFileVersion,
  deleteEnvFileVersion,
  listEnvFiles,
  newestEnvFileVersion,
  renameEnvFile,
  revealEnvFileVersion,
  type EnvFileUsage,
  type EnvFileVersionView,
  type EnvFileView,
  type RevealedEnvFileVersion,
} from '@/utils/envFileCommands'

/** What env files are, behind the info icon beside the title. */
const ENV_FILES_INFO =
  "Named files for the model's containers, attached to a replica when you deploy: KEY=value "
  + 'files the containers read their environment from, or any file mounted into the containers '
  + 'at a path you choose. Every env file is secret: its content is stored encrypted and shown '
  + 'only when an administrator reveals it.'

const ENV_FILE_USAGES: EnvFileUsage[] = ['variables', 'mounted']

const ENV_FILE_USAGE_LABELS: Record<EnvFileUsage, string> = {
  variables: 'Variables',
  mounted: 'Mounted file',
}

const ENV_FILE_USAGE_DESCRIPTIONS: Record<EnvFileUsage, string> = {
  variables: "KEY=value lines, read into the containers' environment.",
  mounted: 'Any text, such as a token, a certificate or a configuration file, put into the '
    + 'containers read-only at a path you choose when you deploy.',
}

const auth = useAuthStore()

const envFiles = ref<EnvFileView[] | null>(null)
const loadError = ref<ApiFailure | null>(null)

const editorOpen = ref(false)
const editedEnvFile = ref<EnvFileView | null>(null)
const editedBasedOnVersionNumber = ref(0)
const editorEnvFileName = ref('')
const editorEnvFileUsage = ref<EnvFileUsage>('variables')
const editorEnvFileText = ref('')
const editorPending = ref(false)
const editorError = ref<ApiFailure | null>(null)

const renameOpen = ref(false)
const renamedEnvFile = ref<EnvFileView | null>(null)
const renameEnvFileName = ref('')
const renamePending = ref(false)
const renameError = ref<ApiFailure | null>(null)

const revealed = ref<RevealedEnvFileVersion | null>(null)

/** The usage of the env file the editor writes: chosen for a new one, fixed for a saved one. */
const editorUsage = computed<EnvFileUsage>(() =>
  editedEnvFile.value === null ? editorEnvFileUsage.value : editedEnvFile.value.env_file_usage,
)

const editedNewestVersion = computed(() =>
  editedEnvFile.value === null ? null : newestEnvFileVersion(editedEnvFile.value),
)

onMounted(refresh)

async function refresh(): Promise<void> {
  try {
    envFiles.value = await listEnvFiles()
    loadError.value = null
  } catch (error) {
    loadError.value = apiFailureOf(error, 'The env files could not be listed')
  }
}

function replaceEnvFile(updated: EnvFileView): void {
  const current = envFiles.value ?? []
  const index = current.findIndex((envFile) => envFile.env_file_id === updated.env_file_id)
  envFiles.value = index === -1
    ? [...current, updated]
    : current.map((envFile, position) => (position === index ? updated : envFile))
}

function openCreateDialog(): void {
  editedEnvFile.value = null
  editedBasedOnVersionNumber.value = 0
  editorEnvFileName.value = ''
  editorEnvFileUsage.value = 'variables'
  editorEnvFileText.value = ''
  editorError.value = null
  editorOpen.value = true
}

function openEditDialog(envFile: EnvFileView): void {
  editedEnvFile.value = envFile
  editedBasedOnVersionNumber.value = newestEnvFileVersion(envFile)?.env_file_version_number ?? 0
  editorEnvFileName.value = envFile.env_file_name
  editorEnvFileText.value = ''
  editorError.value = null
  editorOpen.value = true
}

async function loadNewestVersionText(): Promise<void> {
  const newest = editedNewestVersion.value
  if (newest === null) return
  editorPending.value = true
  try {
    editorEnvFileText.value = (await revealEnvFileVersion(newest.env_file_version_id)).env_file_text
    editedBasedOnVersionNumber.value = newest.env_file_version_number
    editorError.value = null
  } catch (error) {
    editorError.value = apiFailureOf(error, 'The current version could not be revealed')
  } finally {
    editorPending.value = false
  }
}

async function submitEditor(): Promise<void> {
  const envFile = editedEnvFile.value
  if (envFile === null && !ENV_FILE_NAME_PATTERN.test(editorEnvFileName.value)) {
    editorError.value = localFailure(
      'The filename may use letters, digits, dots, hyphens and underscores, at most 128 characters.',
    )
    return
  }
  editorPending.value = true
  editorError.value = null
  try {
    const saved = envFile === null
      ? await createEnvFile(editorEnvFileName.value, editorEnvFileUsage.value, editorEnvFileText.value)
      : await createEnvFileVersion(
        envFile.env_file_id,
        editedBasedOnVersionNumber.value,
        editorEnvFileText.value,
      )
    replaceEnvFile(saved)
    editorEnvFileText.value = ''
    editorOpen.value = false
  } catch (error) {
    editorError.value = apiFailureOf(error, 'The env file could not be saved')
  } finally {
    editorPending.value = false
  }
}

function openRenameDialog(envFile: EnvFileView): void {
  renamedEnvFile.value = envFile
  renameEnvFileName.value = envFile.env_file_name
  renameError.value = null
  renameOpen.value = true
}

async function submitRename(): Promise<void> {
  const envFile = renamedEnvFile.value
  if (envFile === null) return
  if (!ENV_FILE_NAME_PATTERN.test(renameEnvFileName.value)) {
    renameError.value = localFailure(
      'The filename may use letters, digits, dots, hyphens and underscores, at most 128 characters.',
    )
    return
  }
  renamePending.value = true
  renameError.value = null
  try {
    replaceEnvFile(await renameEnvFile(envFile.env_file_id, renameEnvFileName.value))
    renameOpen.value = false
  } catch (error) {
    renameError.value = apiFailureOf(error, 'The env file could not be renamed')
  } finally {
    renamePending.value = false
  }
}

async function reveal(version: EnvFileVersionView): Promise<void> {
  try {
    revealed.value = await revealEnvFileVersion(version.env_file_version_id)
    loadError.value = null
  } catch (error) {
    loadError.value = apiFailureOf(error, 'The version could not be revealed')
  }
}

async function deleteVersion(envFile: EnvFileView, version: EnvFileVersionView): Promise<void> {
  const replicaCount = version.pinned_by_inference_service_replica_ids.length
  const affected = replicaCount === 0
    ? 'No replica runs with it.'
    : `${replicaCount} replica${replicaCount === 1 ? ' runs' : 's run'} with it; ` +
      'they keep running, show it as removed, and cannot start with it again.'
  if (
    !window.confirm(
      `Delete version ${version.env_file_version_number} of ` +
        `${envFile.env_file_name} for good? Its values cannot be ` +
        `recovered. ${affected}`,
    )
  ) {
    return
  }
  try {
    replaceEnvFile(await deleteEnvFileVersion(version.env_file_version_id))
    loadError.value = null
  } catch (error) {
    loadError.value = apiFailureOf(error, 'The version could not be deleted')
  }
}

function formatTimestamp(timestamp: string | null): string {
  if (timestamp === null) return ''
  return new Date(timestamp).toLocaleString()
}
</script>
