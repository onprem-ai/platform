/**
 * The addresses of a deploy profile's page, written the way git hosting sites write a
 * repository's directories and files, with the model catalog in place of owner/repo:
 *
 * - `/models/<catalog>/tree/<deploy profile path>`: the profile's overview; with
 *   `?tab=revisions`, its revisions.
 * - `/models/<catalog>/blob/<deploy profile path>/<file path>`: one of its files. The
 *   address alone does not say where the profile's path ends; the control plane answers
 *   it (GET /api/v1/model-catalog/deploy-profiles/find-by-path).
 *
 * `?revision=<commit>` on either shows the files as that commit of the catalog holds them.
 *
 * - `/deployed-profiles/<digest>`: the files a deploy ran, kept after its service is
 *   removed; `?file=` opens one of them.
 *
 * A path's slashes stay slashes in the address: the route parameter repeats one segment
 * per directory, and these helpers turn a path into that parameter and back.
 */

import type { RouteLocationRaw, RouteParamValue } from 'vue-router'
import { RouteNames } from './route-names'

/** A repository path as the repeated route parameter: one entry per segment. */
export function pathSegments(path: string): string[] {
  return path.split('/').filter((segment) => segment !== '')
}

/** The repeated route parameter as the repository path it spells. */
export function joinedPath(value: RouteParamValue | RouteParamValue[] | undefined): string {
  if (value === undefined) return ''
  return Array.isArray(value) ? value.join('/') : value
}

/** The overview of one deploy profile; with a revision, its files at that commit. */
export function deployProfileRoute(
  modelCatalogId: string,
  deployProfilePath: string,
  modelCatalogRevisionId: string | null = null,
): RouteLocationRaw {
  return {
    name: RouteNames.DeployProfile,
    params: { modelCatalogId, deployProfilePath: pathSegments(deployProfilePath) },
    ...(modelCatalogRevisionId === null ? {} : { query: { revision: modelCatalogRevisionId } }),
  }
}

/** The files a deploy ran: by their digest, or by the id of an inference service or a
 * replica that ran them, which the page replaces by the digest. */
export function deployedProfileRoute(deployedProfile: string, filePath: string | null = null): RouteLocationRaw {
  return {
    name: RouteNames.DeployedProfile,
    params: { deployedProfile },
    ...(filePath === null ? {} : { query: { file: filePath } }),
  }
}

/** The revisions of one deploy profile: the overview's address with `?tab=revisions`. */
export function deployProfileRevisionsRoute(modelCatalogId: string, deployProfilePath: string): RouteLocationRaw {
  return {
    name: RouteNames.DeployProfile,
    params: { modelCatalogId, deployProfilePath: pathSegments(deployProfilePath) },
    query: { tab: 'revisions' },
  }
}

/** One file of a deploy profile, by its path below the profile's directory; without a
 * file, the profile's files view opens the file the control plane opens first. */
export function deployProfileFileRoute(
  modelCatalogId: string,
  deployProfilePath: string,
  filePath: string | null = null,
  modelCatalogRevisionId: string | null = null,
): RouteLocationRaw {
  const repositoryPath = filePath ? `${deployProfilePath}/${filePath}` : deployProfilePath
  return {
    name: RouteNames.DeployProfileFile,
    params: { modelCatalogId, repositoryPath: pathSegments(repositoryPath) },
    ...(modelCatalogRevisionId === null ? {} : { query: { revision: modelCatalogRevisionId } }),
  }
}
