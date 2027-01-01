---
name: deploy-model
description: >-
  Deploy a model on GPUs, add or remove replicas of a running model, or redeploy it on
  its profile's newest version: choose the profile and the GPUs, check before
  deploying, deploy after the operator confirms, and follow the replicas until they
  serve. Download a model ahead of a deploy, and pause, resume or retry a download.
  Use when the operator asks to deploy, run, scale, move, redeploy or download a model,
  or wants one download to go before another.
metadata:
  task: deploy, download, scale or redeploy a model
  operations: inference_services.deploy inference_services.set_replicas inference_services.redeploy inference_services.replicas_undeploy inference_nodes_model_artifacts.request_download inference_nodes_cached_file_sets.pause inference_nodes_cached_file_sets.resume inference_nodes_model_artifacts.model_images_pause inference_nodes_model_artifacts.model_images_resume
  next.inference_nodes_model_artifacts.request_download: >-
    Follow the downloads (inference_nodes_model_artifacts_read, operation
    wait_for_change) until each is downloaded, paused or failed (skill deploy-model,
    step 5).
  next.inference_nodes_cached_file_sets.pause: >-
    The node stops it and keeps what it has. It shows Pausing until the node stopped it,
    then Paused. Resume it when the download that goes first is done.
  next.inference_nodes_model_artifacts.model_images_pause: >-
    The node stops the pull and keeps the finished layers. It shows Pausing until the
    node stopped it, then Paused. Resume it when the download that goes first is done.
  next.inference_nodes_cached_file_sets.resume: >-
    Follow it (inference_nodes_model_artifacts_read, operation wait_for_change) until it
    is downloaded.
  next.inference_nodes_model_artifacts.model_images_resume: >-
    Follow it (inference_nodes_model_artifacts_read, operation wait_for_change) until it
    is downloaded.
  next.inference_services.deploy.dry_run: >-
    Show the operator the model, the inference nodes and GPUs, the replicas and every
    warning. Deploy only after the operator confirms.
  next.inference_services.deploy: >-
    Follow each replica (inference_services_read, operation replicas_wait_for_change)
    until it serves, and report each replica's stage (skill deploy-model, step 4).
  next.inference_services.set_replicas: >-
    Follow each replica (inference_services_read, operation replicas_wait_for_change)
    until it serves, and report each replica's stage (skill deploy-model, step 4).
  next.inference_services.replicas_undeploy: >-
    Report which replicas were removed and what each service keeps. A removed replica
    stays listed as stopping until its inference node confirms the stop.
  next.inference_services.redeploy: >-
    Follow each replica (inference_services_read, operation replicas_wait_for_change)
    until it serves, and report each replica's stage (skill deploy-model, step 4).
---

The stages a replica goes through, and what each warning means, are in
docs:guides/models-and-deployments/deploying-models.md. Read the section for the step you are on.

## 1. Find the model and the GPUs

- What your key may do: `control_plane_read`, operation `api_keys_get_own`. Deploying
  needs inference-services:write; deploying changed profile files needs
  model-catalog:write too. When one is missing, tell the operator now: only a new key
  has it.
- The deploy profile: `model_catalog_read`, operation `deploy_profiles_search` (the
  catalog and the path that name it), and `model_catalog_read`, operation
  `deploy_profiles_get` for what one replica needs (GPU product and count, GPU memory).
- Whether the model already runs: `inference_services_read`, operation `overview`. To
  change a running model, work on its service. A second service of the same model is right
  only for a move without an outage (step 3).
- The GPUs: `inference_services_read`, operation `propose_replica_placement`, answers
  suitable GPUs for the profile, with the reason for each GPU it leaves out.

## 2. Check, then ask

- Run the deploy as a dry run (`inference_services_change`, operation `deploy`): it
  runs every check and answers the warnings, and deploys nothing.
- Tell the operator what you will deploy: the model, the inference nodes and GPUs, the
  number of replicas, and every warning. Deploy only after the operator confirms.

## 3. Deploy

- A new service: `inference_services_change`, operation `deploy`, with a new deploy
  request id from `inference_services_read`, operation `begin_deploy`. A retry of the
  same deploy sends the same id.
- A catalog model with a changed setting (context length, engine option), the catalog
  untouched: name the catalog's profile and send each changed file whole
  as a file replacement of the deploy. The dry run shows what would run. It needs no new
  catalog, draft or copy.
- A profile that is in no catalog: send its files with the deploy and leave the catalog
  id out. The service then takes no redeploy until you save its profile into a catalog
  (`model_catalog_change`, operation `catalogs_files_save_running_deploy_profile`).
- More or fewer replicas of a running service: `inference_services_change`, operation
  `set_replicas`. A replica the list leaves out is undeployed: say which ones before you
  run it.
- Remove, restart or retry one or several replicas, the others untouched:
  `inference_services_change`, operation `replicas_undeploy`;
  `inference_services_change`, operation `replicas_restart`; or
  `inference_services_change`, operation `replicas_retry`. Before undeploy or restart,
  tell the operator which replicas, and what each model keeps serving; act only after
  the operator confirms. Naming a service's last replica undeploys the service.
  Restarted replicas stop together: to keep the model answering, restart them in turns.
- The profile's newest version for a running service, when the model must keep answering:
  deploy it beside the old one, then undeploy the old one
  (docs:guides/models-and-deployments/deploying-models.md, "Move a model to a new version
  without an outage").
- The same when an outage is fine: `inference_services_change`, operation `redeploy`. It
  stops every replica before the new ones load: say so before you run it.
- Another revision of the profile (an older one, to go back): `model_catalog_read`,
  operation `deploy_profiles_revisions_list`, answers the commits that changed the
  profile and which of them the running services use. Send a revision with the deploy
  (a new service) or the redeploy (a running one). Only a revision the answer marks as
  applied can be deployed; the catalog stays at its own revision.

## 4. Follow until it serves

- Follow each replica with `inference_services_read`, operation `replicas_wait_for_change`:
  it answers when the replica's stage changes, so call it again with the state it
  answered until its progress is finished or failed. Downloads can take hours: say so,
  and stop following when the operator does not need to wait.
- A replica that is Blocked or Failed: read its reason and its error report
  (`error_reports_read`, operation `detail`), then follow the skill
  `investigate-failing-model`.
- A profile deployed here for the first time, or redeployed on another revision: offer to
  run the capability tests (`inference_services_change`, operation `capability_tests_run`),
  and run them when the operator agrees. They send test requests to the serving model and
  answer pass or fail per case: tool calls, streamed tool calls, pictures, text free of
  parser markup (docs:guides/models-and-deployments/capability-tests.md). Report every
  failed case with its detail.
- Report the end state: each replica's inference node and stage, and the model name
  clients send.
- Tell the operator how clients reach it: the address clients use (`gateway_read`,
  operation `endpoints`) and whether an API gateway key exists (`api_gateway_read`,
  operation `keys_list`). Without a key every client request is refused: offer to make
  one (`api_gateway_change`, operation `keys_create`), and make it only when the
  operator says so.

## 5. Downloads

How downloads work, and what a pause keeps: docs:guides/models-and-deployments/deploying-models.md
("Pausing a download").

- A deploy downloads what its replicas need. To download ahead of a deploy:
  `inference_nodes_model_artifacts_change`, operation `request_download`, one profile on
  one node.
- Every model weight and image on a node, with state, bytes done and ids:
  `inference_nodes_model_artifacts_read`, operation `overview`. Follow them with
  `inference_nodes_model_artifacts_read`, operation `wait_for_change`. A paused download
  counts as finished there: it moves only when resumed.
- A node downloads a few at a time. To make one go first, pause the others:
  `inference_nodes_cached_file_sets_change`, operation `pause` (model weights, benchmark
  files); `inference_nodes_model_artifacts_change`, operation `model_images_pause`
  (images). Resume each when the first one is done:
  `inference_nodes_cached_file_sets_change`, operation `resume`;
  `inference_nodes_model_artifacts_change`, operation `model_images_resume`.
- A replica that needs a paused download waits and says so; it never fails for the
  pause. Tell the operator which replicas wait.
- A pause of a finished download is refused, and so is a retry of a paused one: resume it.
- A failed download: read its error and error report, fix the cause, then retry:
  `inference_nodes_cached_file_sets_change`, operation `retry`;
  `inference_nodes_model_artifacts_change`, operation `model_images_retry`.
- Not enough disk space on the node: what fills it, `disk_usage_read`, operation `get`.
  To get space back, `disk_usage_change`, operation `prune` (unused, not used in 7 days,
  least recently used first) as a dry run first: show the operator the list, prune
  only once they agree. A pruned item is downloaded again when a deploy needs it, if its
  source still has it. The dry run asks the images' registries: name to the operator each
  image that is gone there, and say that nobody asked the sources of the cached filesets.
  Name in the prune what the operator wants to keep.
  Untracked cached fileset directories (files copied in by hand, kept from an earlier
  installation) are never pruned; nothing downloads them again. When they are large,
  ask the operator whether they may go, and remove each one only on their word:
  `inference_nodes_cached_file_sets_change`, operation `remove`.
