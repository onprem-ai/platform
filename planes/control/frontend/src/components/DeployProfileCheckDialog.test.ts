/**
 * The check results dialog (#186): what the deploy profile checker found, what passed and
 * what could not run -- the control plane's words, untouched, and never a reason to stop.
 *
 * Assertions go through `document.body` because the dialog teleports out of the mount point.
 */

import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import axios from 'axios'
import DeployProfileCheckDialog from '@/components/DeployProfileCheckDialog.vue'
import type { CheckReport } from '@/utils/deployProfileChecks'

vi.mock('axios', () => ({
  default: {
    post: vi.fn(),
    isAxiosError: (error: unknown) => Boolean((error as { isAxiosError?: boolean })?.isAxiosError),
  },
}))
const navigation = vi.hoisted(() => ({ push: vi.fn() }))
vi.mock('vue-router', () => ({
  RouterLink: { template: '<a><slot /></a>' },
  useRouter: () => ({ push: navigation.push }),
}))
vi.mock('@/composables/useControlPlaneFacts', () => ({
  useControlPlaneFacts: () => ({ featureEnabled: () => true }),
}))

const post = vi.mocked(axios.post)

const REPORT: CheckReport = {
  deploy_profile_path: 'rtx6k/ltx-2.3',
  model_catalog_revision_id: 'tree-___probe___',
  problems: [
    {
      rule_id: 'compose.images-pinned',
      severity: 'error',
      file: 'compose.yaml',
      line: 5,
      message: "image 'onpremai/ltx-2.3-server:latest' without a digest",
      next_step: 'pin the image as repository:tag@sha256:<digest>',
    },
    {
      rule_id: 'engine.gpu-memory-limit',
      severity: 'warning',
      file: 'compose.yaml',
      line: null,
      message: "This model's engine sets no GPU memory limit of its own",
      next_step: null,
    },
  ],
  passed: [{ rule_id: 'compose.subset', title: 'The compose file stays inside the AI Deploy Compose subset', reason: null }],
  not_checked: [{ rule_id: 'engine.prefix-caching', title: 'A vLLM chat profile states prefix caching, on or off', reason: "the engine is 'ltx-pipelines'" }],
  error_report_id: null,
}

let wrapper: VueWrapper | null = null
afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  post.mockReset()
  document.body.innerHTML = ''
})

function mountDialog() {
  wrapper = mount(DeployProfileCheckDialog, {
    props: { open: true, modelCatalogId: 'onprem-ai', deployProfilePath: 'rtx6k/ltx-2.3', profileName: 'LTX 2.3' },
    attachTo: document.body,
  })
}

function section(name: string): string {
  return document.body.querySelector(`[data-testid="deploy-profile-check-${name}"]`)?.textContent ?? ''
}

describe('DeployProfileCheckDialog', () => {
  it('asks the control plane for the catalog profile and shows a spinner until it answers', async () => {
    post.mockReturnValue(new Promise(() => {}))
    mountDialog()
    await flushPromises()

    expect(post).toHaveBeenCalledWith('/api/v1/model-catalog/deploy-profiles/check', {
      model_catalog_id: 'onprem-ai',
      deploy_profile_path: 'rtx6k/ltx-2.3',
    })
    expect(document.body.querySelector('[data-testid="deploy-profile-check-loading"]')).not.toBeNull()
    expect(section('errors')).toBe('')
  })

  it('lists errors and warnings with their place and next step, then what passed and what was not checked', async () => {
    post.mockResolvedValue({ data: REPORT })
    mountDialog()
    await flushPromises()

    expect(section('errors')).toContain("image 'onpremai/ltx-2.3-server:latest' without a digest")
    expect(section('errors')).toContain('Next step: pin the image')
    expect(section('errors')).toContain('compose.yaml:5')
    expect(section('warnings')).toContain('sets no GPU memory limit')
    expect(section('warnings')).toContain('compose.yaml ·')
    expect(section('hints')).toContain('None.')
    expect(section('passed')).toContain('stays inside the AI Deploy Compose subset')
    expect(section('not-checked')).toContain("the engine is 'ltx-pipelines'")
    expect(document.body.textContent).toContain('none of them prevents a deploy')
  })

  it("shows a failed read with the control plane's reason", async () => {
    post.mockRejectedValue({
      isAxiosError: true,
      response: { status: 404, data: { detail: "Model catalog 'onprem-ai' holds no deploy profile 'rtx6k/ltx-2.3'" } },
    })
    mountDialog()
    await flushPromises()

    const failure = document.body.querySelector('[data-testid="deploy-profile-check-failure"]')
    expect(failure?.textContent).toContain('holds no deploy profile')
  })

  it('hands a finding to the DevOps agent with the profile, the rule and how to check the fix', async () => {
    post.mockResolvedValue({ data: REPORT })
    mountDialog()
    await flushPromises()

    const button = document.body.querySelector(
      '[data-testid="deploy-profile-check-investigate-engine.gpu-memory-limit"]',
    ) as HTMLButtonElement
    button.click()
    await flushPromises()

    expect(navigation.push).toHaveBeenCalledTimes(1)
    const prompt = navigation.push.mock.calls[0][0].query.investigatePrompt as string
    expect(navigation.push.mock.calls[0][0].name).toBe('devops-agent')
    expect(prompt).toContain('"rtx6k/ltx-2.3"')
    expect(prompt).toContain('"onprem-ai"')
    expect(prompt).toContain('- Rule: engine.gpu-memory-limit')
    expect(prompt).toContain("This model's engine sets no GPU memory limit of its own")
    expect(prompt).toContain('operation deploy_profiles_check')
    // The other finding of the same check comes along.
    expect(prompt).toContain('compose.images-pinned')
    expect(wrapper!.emitted('update:open')).toEqual([[false]])
  })

  it('leaves what counts as fixed to the skill and the checker, and asks to confirm each change', async () => {
    post.mockResolvedValue({
      data: {
        ...REPORT,
        problems: [
          {
            rule_id: 'engine.gpu-memory-share-written',
            severity: 'hint',
            file: 'compose.yaml',
            line: 22,
            message: 'the value of --gpu-memory-utilization is replaced at deploy',
            next_step: null,
          },
        ],
      },
    })
    mountDialog()
    await flushPromises()

    ;(document.body.querySelector(
      '[data-testid="deploy-profile-check-investigate-engine.gpu-memory-share-written"]',
    ) as HTMLButtonElement).click()
    await flushPromises()

    const prompt = navigation.push.mock.calls.at(-1)![0].query.investigatePrompt as string
    expect(prompt).toContain('with every finding the change added or removed')
    expect(prompt).toContain('Each change needs my confirmation first')
    expect(prompt).not.toContain('must be gone')
    expect(prompt).not.toContain('can stay')
  })
})
