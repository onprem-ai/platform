---
title: Architecture
order: 1
description: System overview: the two planes, the control plane's services, the inference node's software, and how they connect.
---

The platform has two planes.

- The **control plane** holds the user interface, the API, and the state.
- The **inference plane** is your GPU hardware. Each machine runs one inference node.

## Control Plane

The control plane runs these services:

| Service | Purpose |
|---|---|
| Control-plane backend | The API, the desired state, and the records |
| Frontend | The operator user interface |
| API gateway | Serves model requests through OpenAI- and Anthropic-compatible routes |
| PostgreSQL | The records: models, nodes, sessions, test results, error reports |
| VictoriaMetrics | The metric history |
| Redis | Live updates between backend instances |
| Object storage | Error report packages and other large objects |

A control-plane backend instance keeps no files of its own. See [Data Directories](../guides/machine-administration/data-directories.md).

## Inference Node

Each GPU machine runs one inference node. The node:

- holds the model weights on its own disk;
- starts and stops the model containers and processes;
- measures the host and every GPU;
- sends telemetry, metrics, and error reports to the control plane.

The node keeps its own local database. It works on its own while the connection to the control plane is down, and reports what happened when the connection returns.

## How the Planes Connect

Each inference node makes outbound connections only:

- one long-lived connection to the control plane, for management;
- one connection to the API gateway, for model requests;
- one connection for metrics.

The control plane never connects inbound to an inference node. This is what lets you install a node behind a firewall, without inbound rules or a VPN.

## Division of Work

The inference node produces signals. The control plane judges, records, and notifies.

The node measures its machine and reports what it sees. The control plane stores what the nodes report, shows it to you, and draws the conclusions. No inference node makes a judgement about the platform.
