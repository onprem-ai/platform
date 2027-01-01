import { createRouter, createWebHistory, type LocationQueryValue } from 'vue-router'
import { RouteNames } from './route-names'
import { joinedPath } from './deploy-profile-routes'
import { featureFlagGuard } from '@/router/feature-flag-guard'
import { authenticationGuard } from './authentication-guard'
import { newReleaseGuard } from './new-release-guard'
import InfrastructurePage from '@/pages/InfrastructurePage.vue'
import ErrorReportsPage from '@/pages/ErrorReportsPage.vue'
import ErrorReportPage from '@/pages/ErrorReportPage.vue'
import DownloadsPage from '@/pages/DownloadsPage.vue'
import LoginPage from '@/pages/LoginPage.vue'
import SetupPage from '@/pages/SetupPage.vue'
import SignedOutPage from '@/pages/SignedOutPage.vue'
import RecoveryPage from '@/pages/RecoveryPage.vue'
import ModelsPage from '@/pages/ModelsPage.vue'
import DeployProfileManifestPage from '@/pages/DeployProfileManifestPage.vue'
import DeployPage from '@/pages/DeployPage.vue'
import McpAccessPage from '@/pages/McpAccessPage.vue'
import AgentAccessConfirmPage from '@/pages/AgentAccessConfirmPage.vue'
import DeploymentsPage from '@/pages/DeploymentsPage.vue'
import ApisPage from '@/pages/ApisPage.vue'
import UpdatesPage from '@/pages/UpdatesPage.vue'
import ConfigPage from '@/pages/ConfigPage.vue'
import StatusPage from '@/pages/StatusPage.vue'
import AlertsPage from '@/pages/AlertsPage.vue'
import NotificationsPage from '@/pages/NotificationsPage.vue'
import UsagePage from '@/pages/UsagePage.vue'
import AgentPage from '@/pages/AgentPage.vue'
import DocumentationPage from '@/pages/DocumentationPage.vue'
import HomePage from '@/pages/HomePage.vue'
import PlaygroundPage from '@/pages/PlaygroundPage.vue'

// Typed route meta: every page route declares its own `title` (shown in the
// header dropdown trigger). Declaring it directly on the route -- instead of
// a separate name-keyed lookup map -- means a rename of `name` or `path`
// cannot leave a stale, silently-unmatched map key behind. Routes with no
// operator-visible title (home, login, setup, notifications) declare
// `title: ''`; the field is required by the type, so leaving it out is a
// compile error rather than a silent ''.
declare module 'vue-router' {
  interface RouteMeta {
    title: string
    /** Routes that are views of one page share it: switching between them keeps the
     * page mounted (its header and its reads) instead of mounting it again. Left out,
     * the route's name keys the page. */
    pageKey?: string
  }
}

/** One query parameter's value, or null when the link names none. */
function queryValue(value: LocationQueryValue | LocationQueryValue[] | undefined): string | null {
  return typeof value === 'string' && value !== '' ? value : null
}

const router = createRouter({
  history: createWebHistory(),
  routes: [
    {
      path: '/',
      redirect: '/home'
    },
    {
      path: '/home',
      name: RouteNames.Home,
      component: HomePage,
      meta: { title: '' }
    },
    {
      path: '/login',
      name: RouteNames.Login,
      component: LoginPage,
      // Routes are protected by default (see authentication-guard.ts).
      // Only add `meta: { public: true }` to pages that must be reachable
      // while logged out.
      meta: { public: true, title: '' }
    },
    {
      path: '/setup',
      name: RouteNames.Setup,
      component: SetupPage,
      meta: { public: true, title: '' }
    },
    {
      path: '/signed-out',
      name: RouteNames.SignedOut,
      component: SignedOutPage,
      meta: { public: true, title: '' }
    },
    {
      // A recovery sign-in link made on the machine (python -m
      // control_plane.recovery sign-in-link) opens here; the token is in the fragment.
      path: '/recovery',
      name: RouteNames.Recovery,
      component: RecoveryPage,
      meta: { public: true, title: '' }
    },
    {
      // The open detail tab is the last path segment (/servers/work,
      // /servers/none for collapsed); /servers opens the tab chosen last.
      path: '/servers/:tab?',
      name: RouteNames.Servers,
      component: InfrastructurePage,
      meta: { title: 'Servers' }
    },
    {
      path: '/error-reports',
      name: RouteNames.ErrorReports,
      component: ErrorReportsPage,
      meta: { title: 'Error reports' }
    },
    {
      // One error report; `errorReportId` arrives as a prop.
      path: '/error-reports/:errorReportId',
      name: RouteNames.ErrorReport,
      component: ErrorReportPage,
      props: true,
      meta: { title: 'Error reports' }
    },
    {
      path: '/downloads',
      name: RouteNames.Downloads,
      component: DownloadsPage,
      meta: { title: 'Downloads' }
    },
    {
      // Downloads of one inference node; `inferenceNodeId` arrives as a prop.
      path: '/nodes/:inferenceNodeId/downloads',
      name: RouteNames.InferenceNodeDownloads,
      component: DownloadsPage,
      props: true,
      meta: { title: 'Downloads' }
    },
    {
      path: '/models',
      name: RouteNames.Models,
      component: ModelsPage,
      meta: { title: 'Models' }
    },
    {
      // One model catalog: its repository, git access, settings and removal.
      path: '/deployment-catalogs/:modelCatalogId',
      name: RouteNames.ModelCatalog,
      component: () => import('@/pages/ModelCatalogPage.vue'),
      props: true,
      meta: { title: 'Model Deployment Catalog' }
    },
    {
      // One deploy profile's overview: its GPU memory, benchmarks and check results,
      // drawn from its files; with `?tab=revisions`, the commits that changed it.
      // Addressed like a directory on a git hosting site, with the
      // model catalog in place of owner/repo: /models/<catalog>/tree/<deploy profile
      // path> (deploy-profile-routes.ts).
      path: '/models/:modelCatalogId/tree/:deployProfilePath+',
      name: RouteNames.DeployProfile,
      component: DeployProfileManifestPage,
      props: (route) => ({
        modelCatalogId: route.params.modelCatalogId,
        deployProfilePath: joinedPath(route.params.deployProfilePath),
        // At a commit the page shows the files: the overview's figures are the current
        // profile's.
        view: route.query.tab === 'revisions' ? 'revisions' : queryValue(route.query.revision) !== null ? 'files' : 'overview',
        modelCatalogRevisionId: queryValue(route.query.revision),
      }),
      meta: { title: 'Models', pageKey: 'deploy-profile-page' }
    },
    {
      // One file of a deploy profile, addressed like a file on a git hosting site:
      // /models/<catalog>/blob/<repository path of the file>. The page asks the control
      // plane which profile holds the path; a profile's own path opens its files view.
      path: '/models/:modelCatalogId/blob/:repositoryPath+',
      name: RouteNames.DeployProfileFile,
      component: DeployProfileManifestPage,
      props: (route) => ({
        modelCatalogId: route.params.modelCatalogId,
        repositoryPath: joinedPath(route.params.repositoryPath),
        view: 'files',
        modelCatalogRevisionId: queryValue(route.query.revision),
      }),
      meta: { title: 'Models', pageKey: 'deploy-profile-page' }
    },
    {
      // The files a deploy ran, the operator's edits included, by their digest; kept
      // after the service, the deploy profile or its catalog is removed.
      path: '/deployed-profiles/:deployedProfile',
      name: RouteNames.DeployedProfile,
      component: () => import('@/pages/DeployedProfilePage.vue'),
      props: (route) => ({
        deployedProfile: route.params.deployedProfile,
        filePath: queryValue(route.query.file),
      }),
      meta: { title: 'Files as deployed', pageKey: 'deployed-profile-page' }
    },
    {
      // Deploy one deploy profile; the pair arrives as `?catalog=` and `?profile=` (a
      // deploy profile path is unique only within its model catalog), passed as props.
      // `?service=` preselects one of the profile's running inference services;
      // `?revision=` deploys the profile as that commit of its catalog holds it.
      path: '/deploy',
      name: RouteNames.Deploy,
      component: DeployPage,
      props: (route) => ({
        modelCatalogId: queryValue(route.query.catalog),
        deployProfilePath: queryValue(route.query.profile),
        inferenceServiceId: queryValue(route.query.service),
        modelCatalogRevisionId: queryValue(route.query.revision),
      }),
      meta: { title: 'Deploy' }
    },
    {
      path: '/deployments',
      name: RouteNames.Deployments,
      component: DeploymentsPage,
      meta: { title: 'Deployments' }
    },
    {
      path: '/mcp-access',
      name: RouteNames.McpAccess,
      component: McpAccessPage,
      meta: { title: 'MCP access' }
    },
    {
      // The link an AI agent answers with: its values are in the fragment, which stays
      // in the browser across the sign-in (`utils/authRedirect.ts`).
      path: '/mcp-access/confirm',
      name: RouteNames.AgentAccessConfirm,
      component: AgentAccessConfirmPage,
      meta: { title: 'MCP access' }
    },
    {
      path: '/apis',
      name: RouteNames.Apis,
      component: ApisPage,
      meta: { title: 'APIs' }
    },
    {
      path: '/integrations',
      redirect: '/apis'
    },
    {
      path: '/api-keys',
      redirect: '/apis'
    },
    {
      path: '/api-gateway',
      redirect: '/apis'
    },
    {
      path: '/audit',
      name: RouteNames.AuditLog,
      component: () => import('@/pages/AuditPage.vue'),
    },
    {
      // Each tab of the Configuration page has its own path (/config/catalogs);
      // /config is General.
      path: '/config/:tab?',
      name: RouteNames.Config,
      component: ConfigPage,
      meta: { title: 'Configuration' }
    },
    {
      path: '/status',
      name: RouteNames.Status,
      component: StatusPage,
      meta: { title: 'Status' }
    },
    {
      path: '/alerts',
      name: RouteNames.Alerts,
      component: AlertsPage,
      meta: { title: 'Alerts' }
    },
    {
      path: '/notifications',
      name: RouteNames.Notifications,
      component: NotificationsPage,
      meta: { title: '' }
    },
    {
      path: '/alert-notifications',
      redirect: '/notifications'
    },
    {
      path: '/token-experience',
      redirect: { name: RouteNames.Traffic }
    },
    {
      path: '/traffic',
      name: RouteNames.Traffic,
      component: () => import('@/pages/TrafficPage.vue'),
      meta: { title: 'Traffic' }
    },
    {
      path: '/usage',
      name: RouteNames.Usage,
      component: UsagePage,
      meta: { title: 'Usage' }
    },
    {
      path: '/updates',
      name: RouteNames.Updates,
      component: UpdatesPage,
      meta: { title: 'Updates' }
    },
    {
      // One address per page: /docs/<group>/<topic>/<page>, or /docs/<group>/<page>
      // for a page without a topic. /docs and /docs/<group> open
      // the first page (of the first group, of that group).
      path: '/docs/:group?/:page*',
      name: RouteNames.Docs,
      component: DocumentationPage,
      meta: { title: 'Documentation' }
    },
    {
      path: '/documentation',
      redirect: '/docs'
    },
    {
      path: '/playground',
      name: RouteNames.Playground,
      component: PlaygroundPage,
      meta: { title: 'Playground' }
    },
    {
      path: '/devops-agent/chat/:threadId?',
      name: RouteNames.DevopsAgent,
      component: AgentPage,
      meta: { title: 'DevOps Agent', featureFlag: 'devops_agent' }
    },
    {
      path: '/devops-agent',
      redirect: '/devops-agent/chat'
    },
    {
      path: '/locations',
      name: RouteNames.Locations,
      // Loaded on first visit: MapLibre is large, and only the locations beta feature uses it.
      component: () => import('@/pages/LocationsPage.vue'),
      meta: { title: 'Locations', featureFlag: 'locations' }
    },
    {
      path: '/agent',
      redirect: '/devops-agent'
    }
  ]
})

router.beforeEach(authenticationGuard)
router.beforeEach(featureFlagGuard)
router.beforeEach(newReleaseGuard)

export default router
