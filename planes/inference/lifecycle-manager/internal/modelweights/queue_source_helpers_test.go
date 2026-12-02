package modelweights

import (
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/providers"
)

// onpremAiQueueSource is a whole OnPrem AI repository in the download
// queue's persisted shape, the source most queue-backed tests enqueue.
func onpremAiQueueSource(repository string) downloadqueue.Source {
	return downloadqueue.Source{Provider: providers.OnpremAi, Repository: repository}
}

// onpremAiJobSource is a whole OnPrem AI repository as a download job's
// source.
func onpremAiJobSource(repository string) JobSource {
	return JobSource{Provider: providers.OnpremAi, Repository: repository}
}
