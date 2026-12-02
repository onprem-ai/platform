<template>
  <Dialog :open="open" @update:open="(value: boolean) => emit('update:open', value)">
    <DialogContent class="sm:max-w-xl">
      <DialogHeader>
        <DialogTitle>Env files of {{ replicaLabel }}</DialogTitle>
        <DialogDescription>
          The replica reads its variables env files in this order; a later file overrides an
          earlier one for the same variable. Each mounted env file is put into every
          container of the replica, read-only, at its container path. Create and edit env
          files under
          <RouterLink
            :to="{ name: RouteNames.Config, params: { tab: 'env-files' } }"
            class="underline underline-offset-2"
            data-testid="replica-env-files-config-link"
          >Configuration → Env files</RouterLink>.
        </DialogDescription>
      </DialogHeader>

      <div v-if="envFiles === null && loadError === null" class="flex justify-center py-4">
        <Loader2 class="h-4 w-4 animate-spin text-muted-foreground" data-testid="replica-env-files-loading" />
      </div>
      <ApiFailureMessage
        v-else-if="loadError !== null"
        :failure="loadError"
        data-testid="replica-env-files-load-error"
        class="select-text whitespace-pre-wrap break-words text-sm text-destructive"
      />
      <div v-else class="flex flex-col gap-4 text-sm">
        <section class="flex flex-col gap-2">
          <h3 class="font-medium">Variables</h3>
          <EnvFileListEditor
            :env-file-ids="draftEnvFileIds"
            :env-files="variablesEnvFiles"
            test-id="replica-env-files-variables"
            @update:env-file-ids="(envFileIds) => (draftEnvFileIds = envFileIds)"
          />
        </section>

        <section class="flex flex-col gap-2">
          <h3 class="font-medium">Mounted files</h3>
          <ol class="flex flex-col gap-1" data-testid="replica-env-files-mounts">
            <li
              v-for="(mount, position) in draftMounts"
              :key="mount.env_file_id"
              class="flex items-center gap-2 rounded-md border px-2 py-1 text-xs"
              :data-testid="`replica-env-files-mount-${position}`"
            >
              <span class="min-w-0 truncate font-mono">{{ envFileName(mount.env_file_id) }}</span>
              <span class="text-muted-foreground">at</span>
              <span class="min-w-0 flex-1 truncate font-mono">{{ mount.container_path }}</span>
              <Button
                variant="ghost"
                size="xs"
                :aria-label="`Detach ${envFileName(mount.env_file_id)}`"
                @click="detachMount(position)"
              ><X class="h-3 w-3" /></Button>
            </li>
            <li
              v-if="draftMounts.length === 0"
              class="text-xs text-muted-foreground"
              data-testid="replica-env-files-mounts-none"
            >None</li>
          </ol>
          <form class="flex flex-wrap items-end gap-2" @submit.prevent="attachMount">
            <label class="flex min-w-0 flex-1 flex-col gap-1 text-xs">
              Mounted env file
              <select
                v-model="newMountEnvFileId"
                class="h-8 rounded-md border border-input bg-background px-2 text-xs text-foreground"
                data-testid="replica-env-files-mount-choice"
                :disabled="attachableMountedEnvFiles.length === 0"
              >
                <option value="" disabled>
                  {{ mountedEnvFiles.length === 0
                    ? 'No mounted env files exist; create one under Configuration → Env files'
                    : attachableMountedEnvFiles.length === 0 ? 'Every mounted env file is attached' : 'Choose a mounted env file...' }}
                </option>
                <option
                  v-for="envFile in attachableMountedEnvFiles"
                  :key="envFile.env_file_id"
                  :value="envFile.env_file_id"
                  :disabled="newestVersionIsDeleted(envFile)"
                >
                  {{ envFile.env_file_name }}{{ newestVersionIsDeleted(envFile) ? ' (newest version deleted; save a new version first)' : '' }}
                </option>
              </select>
            </label>
            <label class="flex min-w-0 flex-1 flex-col gap-1 text-xs">
              Container path
              <Input
                v-model="newMountContainerPath"
                class="h-8 font-mono text-xs"
                placeholder="/run/secrets/token.txt"
                data-testid="replica-env-files-mount-path"
              />
            </label>
            <Button
              type="submit"
              size="sm"
              variant="outline"
              data-testid="replica-env-files-mount-add"
              :disabled="newMountEnvFileId === '' || newMountContainerPath.trim() === ''"
              :title="newMountEnvFileId === '' || newMountContainerPath.trim() === '' ? 'Choose a mounted env file and enter its container path' : undefined"
            >Attach</Button>
          </form>
          <p class="text-xs text-muted-foreground">
            The control plane checks each container path when you deploy.
          </p>
        </section>
      </div>

      <DialogFooter>
        <Button variant="outline" @click="emit('update:open', false)">Cancel</Button>
        <Button
          data-testid="replica-env-files-apply"
          :disabled="envFiles === null"
          @click="apply"
        >Apply</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>
</template>

<script setup lang="ts">
/**
 * The env files of one entry of the deploy page's Replicas list: its variables env files
 * in order, and its mounted env files, each at a container path. The page owns the
 * entry and the env file list; this dialog edits a copy and hands it back on Apply.
 * Which container path is allowed, and whether the inference node's software can run a
 * mounted env file, is the control plane's to judge at deploy.
 */
import { computed, ref, watch } from 'vue'
import { Loader2, X } from 'lucide-vue-next'
import { RouterLink } from 'vue-router'
import { RouteNames } from '@/router/route-names'
import ApiFailureMessage from '@/components/ApiFailureMessage.vue'
import EnvFileListEditor from '@/components/EnvFileListEditor.vue'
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
import type { ApiFailure } from '@/utils/error'
import { newestEnvFileVersion, type EnvFileView } from '@/utils/envFileCommands'
import type { ReplicaEnvFileMount } from '@/utils/inferenceServiceCommands'

const props = defineProps<{
  open: boolean
  replicaLabel: string
  /** null until the control plane listed them. */
  envFiles: EnvFileView[] | null
  loadError: ApiFailure | null
  envFileIds: string[]
  envFileMounts: ReplicaEnvFileMount[]
}>()

const emit = defineEmits<{
  (event: 'update:open', open: boolean): void
  (event: 'apply', envFileIds: string[], envFileMounts: ReplicaEnvFileMount[]): void
}>()

const draftEnvFileIds = ref<string[]>([])
const draftMounts = ref<ReplicaEnvFileMount[]>([])
const newMountEnvFileId = ref('')
const newMountContainerPath = ref('')

// Each opening starts from the entry as it is now.
watch(
  () => props.open,
  (open) => {
    if (!open) return
    draftEnvFileIds.value = [...props.envFileIds]
    draftMounts.value = props.envFileMounts.map((mount) => ({ ...mount }))
    newMountEnvFileId.value = ''
    newMountContainerPath.value = ''
  },
  { immediate: true },
)

const variablesEnvFiles = computed(() =>
  (props.envFiles ?? []).filter((envFile) => envFile.env_file_usage === 'variables'),
)
const mountedEnvFiles = computed(() =>
  (props.envFiles ?? []).filter((envFile) => envFile.env_file_usage === 'mounted'),
)
const attachableMountedEnvFiles = computed(() =>
  mountedEnvFiles.value.filter(
    (envFile) => !draftMounts.value.some((mount) => mount.env_file_id === envFile.env_file_id),
  ),
)

function envFileName(envFileId: string): string {
  return props.envFiles?.find((envFile) => envFile.env_file_id === envFileId)?.env_file_name ?? envFileId
}

function newestVersionIsDeleted(envFile: EnvFileView): boolean {
  return newestEnvFileVersion(envFile)?.deleted_at != null
}

function attachMount(): void {
  const containerPath = newMountContainerPath.value.trim()
  if (newMountEnvFileId.value === '' || containerPath === '') return
  draftMounts.value = [
    ...draftMounts.value,
    { env_file_id: newMountEnvFileId.value, container_path: containerPath },
  ]
  newMountEnvFileId.value = ''
  newMountContainerPath.value = ''
}

function detachMount(position: number): void {
  draftMounts.value = draftMounts.value.filter((_, index) => index !== position)
}

function apply(): void {
  emit('apply', [...draftEnvFileIds.value], draftMounts.value.map((mount) => ({ ...mount })))
  emit('update:open', false)
}
</script>
