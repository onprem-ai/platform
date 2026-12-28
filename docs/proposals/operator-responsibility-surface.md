# Where to show an engine's bundled runtime

The [hardware panel](../architecture/hardware-detection.md) already groups
dependencies by form and distinguishes the CUDA driver from the optional
host toolkit. The remaining question depends on
[engine runtime reporting](engine-accelerator-runtime-reporting.md).

When two images on the same host bundle different runtimes, should each
version appear in the containerized group beside the engine name or in
the engine details? A reader needs to distinguish the host driver's
compatibility ceiling, the optional host toolkit and the runtime supplied
by each engine image. Show what an incompatible version prevents and
which component would need to change.
