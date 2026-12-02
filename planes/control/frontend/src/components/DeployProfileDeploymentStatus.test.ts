import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import DeployProfileDeploymentStatus from '@/components/DeployProfileDeploymentStatus.vue'
import type { DeployProfileDeploymentState } from '@/utils/inferenceServiceReplicaPhases'

const emptyState = (): DeployProfileDeploymentState => ({
  deployingOn: [], deployedOn: [], failedOn: [], otherOn: [],
})
const node = (name: string, replicaCount = 1) => ({
  inferenceNodeId: name,
  inferenceNodeDisplayName: name,
  replicaCount,
})

function mountStatus(state: DeployProfileDeploymentState) {
  return mount(DeployProfileDeploymentStatus, {
    props: { state },
    global: { stubs: { RouterLink: { template: '<a><slot /></a>' } } },
  })
}

describe('DeployProfileDeploymentStatus', () => {
  it('counts the inference nodes a model is deployed on', () => {
    const wrapper = mountStatus({ ...emptyState(), deployedOn: [node('gpu-host-01')] })
    expect(wrapper.text()).toContain('Deployed on 1 inference node')
    expect(wrapper.get('[data-testid="deploy-profile-deployment-status"]').attributes('title'))
      .toContain('gpu-host-01')

    const two = mountStatus({
      ...emptyState(),
      deployedOn: [node('gpu-host-01'), node('gpu-host-02')],
    })
    expect(two.text()).toContain('Deployed on 2 inference nodes')
  })

  it('says it is deploying while a replica is on its way', () => {
    const wrapper = mountStatus({ ...emptyState(), deployingOn: [node('gpu-host-01')] })
    expect(wrapper.text()).toContain('Deploying...')
  })

  it('puts a failure ahead of anything else and carries the complete reason', () => {
    const message = 'MODEL_LOADING exceeded its 30 minute limit after 30 m 4 s'
    const wrapper = mountStatus({
      ...emptyState(),
      deployingOn: [node('gpu-host-02')],
      deployedOn: [node('gpu-host-03')],
      failedOn: [{ ...node('gpu-host-01'), message }],
    })
    expect(wrapper.text()).toContain('Deploy failed on gpu-host-01')
    expect(wrapper.get('[data-testid="deploy-profile-deployment-status"]').attributes('title'))
      .toContain(message)
  })

  it('names a node once and counts the replicas of the profile running there', () => {
    const wrapper = mountStatus({
      ...emptyState(),
      deployedOn: [node('gpu-host-01', 2)],
    })
    // Two services of one profile on one machine is one node, not two.
    expect(wrapper.text()).toContain('Deployed on 1 inference node')
    expect(wrapper.text()).toContain('2 replicas')
    expect(wrapper.get('[data-testid="deploy-profile-deployment-status"]').attributes('title'))
      .toContain('gpu-host-01 x2')
  })

  it('renders nothing when the model is on no inference node', () => {
    expect(mountStatus(emptyState()).find('[data-testid="deploy-profile-deployment-status"]').exists())
      .toBe(false)
  })

  it('says Stopping or Stopped, with no spinner, instead of Deploying...', () => {
    const stopping = mountStatus({
      ...emptyState(),
      otherOn: [{ ...node('gpu-host-01'), phaseLabel: 'Stopping' }],
    })
    expect(stopping.text()).toContain('Stopping on gpu-host-01')
    expect(stopping.text()).not.toContain('Deploying...')
    expect(stopping.find('.animate-spin').exists()).toBe(false)

    const stopped = mountStatus({
      ...emptyState(),
      otherOn: [{ ...node('gpu-host-02'), phaseLabel: 'Stopped' }],
    })
    expect(stopped.text()).toContain('Stopped on gpu-host-02')
    expect(stopped.text()).not.toContain('Deploying...')
    expect(stopped.find('.animate-spin').exists()).toBe(false)
  })

  it('shows an unknown phase name verbatim rather than Deploying...', () => {
    const wrapper = mountStatus({
      ...emptyState(),
      otherOn: [{ ...node('gpu-host-03'), phaseLabel: 'Quiescing' }],
    })
    expect(wrapper.text()).toContain('Quiescing on gpu-host-03')
    expect(wrapper.text()).not.toContain('Deploying...')
  })
})
