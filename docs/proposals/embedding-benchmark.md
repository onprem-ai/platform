# Image embedding benchmarks

The [replica benchmark](../architecture/replica-benchmarks.md) measures text
embeddings. These two image workloads still need a data source and a request
format. Both would request the full vector as JSON floats and report inputs
per second.

| Workload | Image | Inputs per request | Concurrency |
|---|---|---:|---:|
| `embed-image-query/1.0.0` | Photo, 512 px on the longest side | 1 | 1 to 128 |
| `embed-image-indexing/1.0.0` | Document page, 1,024 px on the longest side | 16 | 1 to 64 |

## Open questions

- Use olmOCR-Bench pages for indexing. For queries, which fixed photo set
  represents searches and permits redistribution under its license?
- vLLM accepts image messages one at a time through `/v1/embeddings`.
  Should indexing use single-image requests there or measure a batch
  of 16 through `/v2/embed`? Record the chosen shape in the workload ID
  so results from different request sizes are distinguishable.
