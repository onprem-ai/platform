<template>
  <!-- One deploy profile, named the same way wherever the page names one: its name (or
       its path) as a link to its overview, with the pair it is identified by on hover. -->
  <RouterLink
    v-if="modelCatalogId"
    :to="deployProfileRoute(modelCatalogId, deployProfilePath, modelCatalogRevisionId)"
    class="underline underline-offset-2 hover:text-foreground"
    :class="{ 'font-mono': displayName === null }"
    :title="modelCatalogRevisionId === null
      ? `${modelCatalogId} / ${deployProfilePath}: open its overview`
      : `${modelCatalogId} / ${deployProfilePath}: open its files at commit ${modelCatalogRevisionId}`"
    data-testid="deploy-profile-mention"
  >{{ displayName ?? deployProfilePath }}</RouterLink>
  <!-- Without its catalog the path alone could name another catalog's profile, so it is
       not linked. Absent (a control plane older than this page) reads the same as null:
       a link the router cannot build would fail the whole page. -->
  <span
    v-else
    :class="{ 'font-mono': displayName === null }"
    :title="`${deployProfilePath}: its model catalog is not known here`"
    data-testid="deploy-profile-mention"
  >{{ displayName ?? deployProfilePath }}</span>
</template>

<script setup lang="ts">
/**
 * A mention of one deploy profile, the counterpart of an error report's id-and-link:
 * every page that names a profile uses this, so it reads and links the same everywhere.
 *
 * A deploy profile is named by a pair -- its model catalog and its deploy profile path
 * there (its directory's path from the repository's root) -- because a path is unique
 * only within its catalog, whatever the catalog's source (built in, pushed, or git).
 * The link goes to the profile's page, whose address carries the pair the way a git
 * hosting site addresses a directory: /models/<catalog>/tree/<path>.
 */
import { RouterLink } from 'vue-router'
import { deployProfileRoute } from '@/router/deploy-profile-routes'

withDefaults(defineProps<{
  /** The model catalog the profile was read from; null (or absent) where the caller
   * does not know it, which draws the mention without a link. */
  modelCatalogId: string | null | undefined
  deployProfilePath: string
  /** The profile's display name from its catalog; null shows the path. */
  displayName?: string | null
  /** The catalog commit to open the profile's files at; null opens its overview. */
  modelCatalogRevisionId?: string | null
}>(), {
  displayName: null,
  modelCatalogRevisionId: null,
})
</script>
