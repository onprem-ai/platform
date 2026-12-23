"""The repo-owned alert rule files as data: every rule carries the fields the
Alerts page and the notification routing depend on.

Same read-as-data guard style as the secrets documentation test: the value of
the assertions is that the shipped files -- the ones vmalert actually loads --
hold a complete severity, a summary and a description an operator can act on,
durations vmalert can parse, and the suppression windows the operator-action
series is written for. A rule file that drifts on any of these fails here
before it can fail in production alerting.
"""

import re
from pathlib import Path

import yaml

CONTROL_PLANE_DIRECTORY = Path(__file__).resolve().parents[3]
RULES_DIRECTORY = CONTROL_PLANE_DIRECTORY / "alert-rules"

#: The rule file inventory, pinned: a file added or renamed here is a
#: deliberate change, not an accident of a misplaced path.
RULE_FILES = (
    "gpu-health.yaml",
    "inference-node-resources.yaml",
    "inference-node-service.yaml",
    "inference-node-events.yaml",
    "api-gateway-connection.yaml",
    "api-gateway.yaml",
    "model-serving.yaml",
    "model-test-requests.yaml",
    "metrics-delivery.yaml",
    "alerting.yaml",
    "certificates.yaml",
    "control-plane-requests.yaml",
)

#: The subject each group is named for, as the prefix every alert in it
#: carries (docs/architecture/metrics-and-observability.md, Alert naming). A
#: rule with another prefix belongs in another group. The one exception is
#: the Watchdog heartbeat, whose name is the dead-man's-switch convention
#: external services match on.
GROUP_ALERT_PREFIXES = {
    "gpu-health": ("Gpu",),
    "inference-node-resources": ("InferenceNode",),
    "inference-node-service": ("InferenceNode",),
    "inference-node-events": ("InferenceNode",),
    "api-gateway-connection": ("InferenceNodeApiGateway", "Model"),
    "api-gateway": ("ApiGateway",),
    "model-serving": ("Model",),
    "model-test-requests": ("Model",),
    "metrics-delivery": ("InferenceNode", "Gpu"),
    "alerting": ("Alert", "Metric", "Watchdog"),
    "certificates": ("Certificate",),
    "control-plane-requests": ("ControlPlaneRequests",),
}

#: The payload kinds the inference node writes into its event streams
#: (planes/inference/lifecycle-manager/internal/nodeevents/outbox.go), each with
#: the words an operator reads for it. "Report" names an error report only.
PAYLOAD_KIND_OPERATOR_NAMES = {
    "inference-service-replica-event": "model event",
    "error-report": "error report",
    "software-update": "software update notice",
}
NODE_EVENTS_SOURCE = (
    Path(__file__).resolve().parents[5]
    / "planes"
    / "inference"
    / "lifecycle-manager"
    / "internal"
    / "nodeevents"
    / "outbox.go"
)

SEVERITIES = {"critical", "warning", "info"}
_DURATION = re.compile(r"^\d+(ms|s|m|h)(\d+(ms|s|m|h))*$")


def _load_groups() -> list[tuple[str, dict]]:
    """Every group across every file, with its file name."""
    loaded: list[tuple[str, dict]] = []
    for file_name in RULE_FILES:
        document = yaml.safe_load((RULES_DIRECTORY / file_name).read_text(encoding="utf-8"))
        for group in document["groups"]:
            loaded.append((file_name, group))
    return loaded


def _rules_of(file_name: str) -> dict[str, dict]:
    document = yaml.safe_load((RULES_DIRECTORY / file_name).read_text(encoding="utf-8"))
    return {rule["alert"]: rule for rule in document["groups"][0]["rules"]}


def _operator_text(rule: dict) -> str:
    return rule["annotations"]["summary"] + " " + rule["annotations"]["description"]


def _load_rules() -> list[tuple[str, dict]]:
    """Every rule across every file, with its file name for failure messages."""
    loaded: list[tuple[str, dict]] = []
    for file_name in RULE_FILES:
        document = yaml.safe_load((RULES_DIRECTORY / file_name).read_text(encoding="utf-8"))
        for group in document["groups"]:
            for rule in group["rules"]:
                loaded.append((file_name, rule))
    return loaded


class TestRuleFileInventory:
    def test_every_rule_file_exists(self) -> None:
        for file_name in RULE_FILES:
            assert (RULES_DIRECTORY / file_name).is_file(), file_name
        assert len(list(RULES_DIRECTORY.glob("*.yaml"))) == len(RULE_FILES)

    def test_alert_names_are_unique_across_files(self) -> None:
        names = [rule["alert"] for _file, rule in _load_rules()]
        assert len(names) == len(set(names))

    def test_one_group_per_file_named_like_the_file(self) -> None:
        """The Alerts page shows the group name; the file is where a developer
        looks for it. One name for both."""
        for file_name in RULE_FILES:
            groups = [group for name, group in _load_groups() if name == file_name]
            assert [group["name"] for group in groups] == [file_name.removesuffix(".yaml")]


class TestAlertNaming:
    """The naming scheme in docs/architecture/metrics-and-observability.md (Alert
    naming): a group is named for its subject, every alert in it starts with the
    subject, and operator text uses one word per concept."""

    def test_every_group_has_a_declared_subject(self) -> None:
        assert {group["name"] for _file, group in _load_groups()} == set(GROUP_ALERT_PREFIXES)

    def test_every_alert_starts_with_its_group_subject(self) -> None:
        for _file, group in _load_groups():
            prefixes = GROUP_ALERT_PREFIXES[group["name"]]
            for rule in group["rules"]:
                assert rule["alert"].startswith(prefixes), (group["name"], rule["alert"])

    def test_report_means_an_error_report_only(self) -> None:
        """"Report" in operator text is an error report. A node's status, its
        metrics, its events, and a GPU's Xid codes each have their own word."""
        for file_name, rule in _load_rules():
            text = re.sub(r"\{\{.*?\}\}", " ", _operator_text(rule)).lower()
            for match in re.finditer(r"(\S+)\s+report(s|ed|ing)?\b", text):
                assert match.group(1) == "error", (file_name, rule["alert"], match.group(0))
            assert not re.match(r"\s*report", text), (file_name, rule["alert"])

    def test_operator_text_uses_the_canonical_words(self) -> None:
        """One name per concept: the API gateway (never bare "gateway"), the GPU
        (never "card"), and no component of the alerting stack by its product
        or internal name."""
        forbidden = (
            r"(?<!api )\bgateway\b",
            r"\bcards?\b",
            r"\bhost\b",
            r"\bsmoke\b",
            r"\blease\b",
            r"\bmetric store\b",
            r"\bnotification router\b",
            r"\balert evaluation service\b",
            r"\bvm_\w+",
            r"\bvmalert\w*",
            r"\bdcgm\b",
            r"\btunnel\b",
            r"\blifecycle manager\b",
            r"\bmanagement stream\b",
            r"\breconciler\b",
            r"\boutbox\b",
            r"\bevent stream\b",
        )
        for file_name, rule in _load_rules():
            text = _operator_text(rule).lower()
            for pattern in forbidden:
                assert not re.search(pattern, text), (file_name, rule["alert"], pattern)

    def test_every_per_node_rule_names_the_machine_by_its_display_name(self) -> None:
        """A rule about one inference node names it the way the Servers page does,
        never by its id. Rules per model across every node, the alerting rules, and
        the certificate rules (one certificate every node relies on) name none."""
        for file_name, rule in _load_rules():
            description = rule["annotations"]["description"]
            assert "$labels.inference_node_id" not in _operator_text(rule), (
                file_name,
                rule["alert"],
            )
            if "inference node" in description.lower() and file_name not in (
                "api-gateway.yaml",
                "model-test-requests.yaml",
                "certificates.yaml",
            ) and rule["alert"] != "ModelRequestErrorsSustained":
                assert "{{ $labels.display_name }}" in description, (file_name, rule["alert"])


class TestAnnotationsStateWhatWasMeasured:
    """An alert says what its expression observed, never a cause, an effect or a
    verdict it did not measure (docs/architecture/metrics-and-observability.md,
    Alert naming)."""

    #: Wordings that turned an observation into an unmeasured claim in shipped alerts.
    UNMEASURED_CLAIMS = (
        r"fell off",
        r"the driver lost",
        r"\bis down\b",
        r"\b(is|are) (failing or blocked|degrading|blind)\b",
        r"\bis a defect\b",
        r"\bpoints? at\b",
        r"\bpredicts?\b",
        r"\bprecedes?\b",
        r"\bindicates?\b",
        r"\b(usual|likely|probably|usually|often because)\b",
        r"\bmay be\b",
        r"\bsomeone\b",
        r"\bbeing scanned\b",
        r"\bstuck in a loop\b",
        r"\bstarves?\b",
        r"\bnobody received\b",
        r"\breal client traffic\b",
    )

    def test_no_annotation_claims_what_the_rule_did_not_measure(self) -> None:
        for file_name, rule in _load_rules():
            text = _operator_text(rule).lower()
            for pattern in self.UNMEASURED_CLAIMS:
                assert not re.search(pattern, text), (file_name, rule["alert"], pattern)

    def test_the_silent_rules_say_that_only_missing_samples_were_measured(self) -> None:
        rules = _rules_of("metrics-delivery.yaml")
        for name in ("InferenceNodeMetricsSilent", "GpuMetricsSilent"):
            description = rules[name]["annotations"]["description"]
            assert "measures only that samples are missing" in description, name

    def test_an_idle_gpu_is_not_throttled(self) -> None:
        """Bit 0 of the throttle reasons is "GPU idle": the rule masks it out."""
        expression = _rules_of("gpu-health.yaml")["GpuThrottleSustained"]["expr"]
        mask = re.search(
            r"bitmap_and\(onprem_ai_gpu_throttle_reasons_bitmask, (\d+)\) > 0", expression
        )
        assert mask is not None
        assert int(mask.group(1)) == 0xFFFFFFFF & ~1


class TestEveryRule:
    def test_has_a_nonempty_expression(self) -> None:
        for file_name, rule in _load_rules():
            assert str(rule.get("expr", "")).strip(), (file_name, rule["alert"])

    def test_has_a_severity_from_the_vocabulary(self) -> None:
        for file_name, rule in _load_rules():
            severity = rule.get("labels", {}).get("severity")
            assert severity in SEVERITIES, (file_name, rule["alert"], severity)

    def test_has_a_summary_and_a_description(self) -> None:
        for file_name, rule in _load_rules():
            annotations = rule.get("annotations", {})
            assert str(annotations.get("summary", "")).strip(), (file_name, rule["alert"])
            assert str(annotations.get("description", "")).strip(), (file_name, rule["alert"])

    def test_durations_parse(self) -> None:
        for file_name, rule in _load_rules():
            assert _DURATION.match(rule["for"]), (file_name, rule["alert"], rule["for"])
            if "keep_firing_for" in rule:
                assert _DURATION.match(rule["keep_firing_for"]), (
                    file_name,
                    rule["alert"],
                    rule["keep_firing_for"],
                )


class TestSuppressionAndHeartbeat:
    def test_the_test_request_rule_suppresses_on_the_operator_action_series(self) -> None:
        """The suppression windows and the series name must stay in step with
        control_plane/operator_actions.py: a drift on either side means the
        rule suppresses nothing (a planned deploy pages as an outage) or
        suppresses too much (a real outage after an action stays silent)."""
        document = yaml.safe_load(
            (RULES_DIRECTORY / "model-test-requests.yaml").read_text(encoding="utf-8")
        )
        rule = document["groups"][0]["rules"][0]
        assert rule["alert"] == "ModelTestRequestsFailing"
        expression = rule["expr"]
        assert "onprem_ai_control_plane_smoke_test_ok" in expression
        # A failed check's samples carry a reason label and a passing check's do
        # not, so a per-series share would read every series as all-pass or
        # all-fail: the share is passes over checks, summed per service.
        assert "share_gt_over_time" not in expression
        # A deploying service gets no test request: its "deploying" samples are no
        # failure and are left out, in place of a fixed window after a deploy that a
        # long download outlasts.
        assert 'sum_over_time(onprem_ai_control_plane_smoke_test_ok{reason!~"deploying|maintenance"}[5m])' in (
            expression
        )
        assert 'count_over_time(onprem_ai_control_plane_smoke_test_ok{reason!~"deploying|maintenance"}[5m])' in (
            expression
        )
        assert "sum by (routing_model_id, inference_service_id)" in expression
        assert 'onprem_ai_control_plane_operator_action{action=~"restart|undeploy"}[15m]' in expression
        assert 'action="deploy"' not in expression
        # A model whose clients got answers in the window is busy, not down: the rule
        # stays quiet. The smoke test's own key never vouches for itself.
        assert (
            'increase(onprem_ai_api_gateway_requests_total{status_class="2xx",'
            'api_gateway_key_name!="service-smoke-test"}[5m])'
        ) in expression
        from control_plane.service_api_keys import service_api_key_name

        assert f'api_gateway_key_name!="{service_api_key_name("smoke-test")}"' in expression

    def test_the_watchdog_heartbeat_is_expected(self) -> None:
        watchdog = _rules_of("alerting.yaml")["Watchdog"]
        assert watchdog["expr"] == "vector(1)"
        assert watchdog["labels"]["severity"] == "info"


class TestFamilyGeneralXidSets:
    """The Xid sets serve the whole inference fleet, not one card: integrated
    (DGX Spark), GeForce 30xx/40xx/50xx, RTX 6000 Ada / RTX PRO 6000, and the
    datacenter line H100/H200/GH200/B200/B300/GB200/GB300. A code a card
    cannot produce never fires; the sets must still carry the codes the
    families CAN produce -- the pins below are the codes the recorded
    evidence says we must not drop again."""

    def _xid_rule(self, alert_name: str) -> dict:
        return _rules_of("gpu-health.yaml")[alert_name]

    @staticmethod
    def _codes(expression: str) -> set[int]:
        return {int(code) for code in re.findall(r"== (\d+)", expression)}

    def test_critical_carries_the_hardware_fault_codes_of_every_family(self) -> None:
        codes = self._codes(self._xid_rule("GpuXidCritical")["expr"])
        # Universal (every family): stopped processing, memory interface, bus.
        assert {43, 46, 57, 58, 79} <= codes
        # ECC-capable cards: double-bit, uncontained, unrecovered.
        assert {48, 95, 140} <= codes
        # Ampere+ datacenter: row remapping failure.
        assert 64 in codes
        # Blackwell line (50xx, RTX PRO, B2xx, GB2xx): the GSP cascade.
        assert {62, 119, 120} <= codes
        # NVLink systems and bridged GeForce: link error.
        assert 74 in codes
        # Grace systems (GH200, GB200, GB300): the C2C chip link.
        assert 121 in codes
        # Power and InfoROM and init.
        assert {54, 125, 143} <= codes

    def test_warning_carries_the_watch_tier_codes(self) -> None:
        codes = self._codes(self._xid_rule("GpuXidWarning")["expr"])
        assert codes == {63, 92, 94, 109, 137}


class TestInferenceNodeResourceAndEarlyWarningRules:
    """The inference node's memory and CPU (every GPU vendor, doubly important
    on unified-memory parts) and the reference's two GPU predictors."""

    def test_memory_pressure_and_cpu_saturation_exist(self) -> None:
        rules = _rules_of("inference-node-resources.yaml")
        memory = rules["InferenceNodeMemoryPressure"]
        assert "onprem_ai_inference_node_memory_used_bytes" in memory["expr"]
        assert "onprem_ai_inference_node_memory_total_bytes" in memory["expr"]
        assert "(onprem_ai_inference_node_cpu_utilization_percent > 95)" in (
            rules["InferenceNodeCpuSaturated"]["expr"]
        )

    def test_every_gpu_and_node_rule_compares_before_joining_the_display_name(self) -> None:
        """``*`` binds tighter than a comparison: the threshold is compared inside
        parentheses, then the join multiplies by 1."""
        for file_name in (
            "gpu-health.yaml",
            "inference-node-resources.yaml",
            "metrics-delivery.yaml",
        ):
            for name, rule in _rules_of(file_name).items():
                expression = rule["expr"]
                if "group_left (display_name)" in expression:
                    assert expression.lstrip().startswith("("), (file_name, name)
                else:
                    # No join to make: the rule reads a control-plane-side
                    # series (the liveness series the control plane writes,
                    # e.g. onprem_ai_control_plane_inference_node_gpu_health
                    # _monitoring_running), which carries display_name as its
                    # own label.
                    assert "onprem_ai_control_plane_inference_node_" in expression, (file_name, name)

    def test_the_ecc_early_warning_uses_the_hour_window(self) -> None:
        rules = _rules_of("gpu-health.yaml")
        expression = rules["GpuEccCorrectableRateHigh"]["expr"]
        # The reference's evidence: 1-hour windows, sustained above 5/hour.
        assert "onprem_ai_gpu_ecc_corrected_volatile_errors_total[1h]" in expression
        assert "* 3600 > 5" in expression

    def test_the_thermal_ramp_is_guarded_against_cold_starts(self) -> None:
        rules = _rules_of("gpu-health.yaml")
        expression = rules["GpuThermalRampRateHigh"]["expr"]
        # Fast ramps are normal from cold; the guard makes the rule mean
        # "cooling failing at operating temperature", not "model just loaded".
        assert "onprem_ai_gpu_temperature_celsius > 70" in expression
        assert "delta(onprem_ai_gpu_temperature_celsius[5m]) > 10" in expression

    def test_the_nvlink_and_memory_temperature_rules_are_planned_ahead(self) -> None:
        """The NVLink systems (H100, H200, B200, GB200) join the fleet after
        the software ships; their early-warning series and rules must already
        be here, sleeping on hardware without NVLink."""
        rules = _rules_of("gpu-health.yaml")
        nvlink = rules["GpuNvlinkErrorRateHigh"]["expr"]
        assert "onprem_ai_gpu_nvlink_replay_errors_total" in nvlink
        assert "onprem_ai_gpu_nvlink_crc_flit_errors_total" in nvlink
        assert "onprem_ai_gpu_nvlink_recovery_errors_total" in nvlink
        memory = rules["GpuMemoryTemperatureSustained"]["expr"]
        assert "onprem_ai_gpu_memory_temperature_celsius >= 95" in memory

    def test_a_link_down_compares_the_gpu_with_its_own_history(self) -> None:
        """A fixed number would fire on every PCIe card without a bridge (0
        links active forever); the GPU's own highest count fires only when a
        link it had goes down."""
        expression = _rules_of("gpu-health.yaml")["GpuNvlinkLinkDown"]["expr"]
        assert "onprem_ai_gpu_nvlink_active_links" in expression
        assert "< max_over_time(onprem_ai_gpu_nvlink_active_links[7d])" in expression

    def test_the_fabric_rules_read_the_state_and_health_labels(self) -> None:
        rules = _rules_of("gpu-health.yaml")
        not_ready = rules["GpuNvlinkFabricNotReady"]
        assert 'onprem_ai_gpu_nvlink_fabric_state{state!="completed"}' in not_ready["expr"]
        assert not_ready["labels"]["severity"] == "critical"
        degraded = rules["GpuNvlinkFabricDegraded"]["expr"]
        assert 'state="completed",health=~"unhealthy|limited-capacity"' in degraded

    def test_every_nvlink_rule_appears_on_the_timeline(self) -> None:
        from control_plane.service_uptime_timeline import ALERT_TIMELINE_ENTRIES

        nvlink_rules = [name for name in _rules_of("gpu-health.yaml") if name.startswith("GpuNvlink")]
        assert len(nvlink_rules) == 4
        for name in nvlink_rules:
            assert name in ALERT_TIMELINE_ENTRIES, name


class TestAlertingRules:
    """The pipeline watches itself because of the recorded silent-drop
    incident: 12+ days of dropped metrics, alerts firing into a no-op
    receiver, nobody noticing."""

    def test_the_silent_drop_detector_watches_ingestion_rejections(self) -> None:
        rules = _rules_of("alerting.yaml")
        assert "vm_rows_ignored_total" in rules["MetricSamplesDropped"]["expr"]
        assert "vmalert_execution_errors_total" in rules["AlertEvaluationErrors"]["expr"]
        assert "vmalert_alerts_send_errors_total" in rules["AlertDeliveryFailures"]["expr"]
        assert (
            "vmalert_remotewrite_dropped_rows_total"
            in rules["AlertHistoryWriteFailures"]["expr"]
        )
        delivery = rules["AlertNotificationDeliveryFailures"]
        assert "alertmanager_notifications_failed_total" in delivery["expr"]
        assert "by (integration)" in delivery["expr"]


class TestApiGatewayConnectionRules:
    """The connection rules read counters, never the sampled open-sessions gauge: a
    connection that dropped every ten minutes for a day never showed in the gauge,
    because each reconnect landed between two samples."""

    def _rules(self) -> dict[str, dict]:
        return _rules_of("api-gateway-connection.yaml")

    def test_no_rule_reads_the_sampled_open_sessions_gauge(self) -> None:
        for name, rule in self._rules().items():
            assert "onprem_ai_api_gateway_inference_api_tunnel_sessions_open" not in rule["expr"], name

    def test_the_unstable_rule_counts_only_disruptions(self) -> None:
        expression = self._rules()["InferenceNodeApiGatewayConnectionUnstable"]["expr"]
        assert "onprem_ai_api_gateway_inference_api_tunnel_sessions_ended_total" in expression
        # The gateway's own shutdown and a replacement session are not disruptions.
        assert 'reason=~"connection_lost|inference_node_closed"' in expression

    def test_the_stall_rule_reads_timeouts_not_refusals(self) -> None:
        expression = self._rules()["InferenceNodeApiGatewayConnectionStalled"]["expr"]
        assert "onprem_ai_api_gateway_backend_kv_cache_poll_timeouts_total" in expression
        assert "poll_failures_total" not in expression



class TestApiGatewayRules:
    """A refusal rule names one cause, so it selects the reasons that have that cause."""

    def test_every_refusal_rule_selects_its_reason(self) -> None:
        reasons = {
            name: re.findall(r'reason="(\w+)"', rule["expr"])
            for name, rule in _rules_of("api-gateway.yaml").items()
            if "onprem_ai_api_gateway_rejections_total" in rule["expr"]
        }
        assert reasons == {
            "ApiGatewayConcurrentRequestLimitReached": ["concurrency_budget"],
            "ApiGatewayModelNotAvailable": ["model_not_available"],
            "ApiGatewayApiKeyChecksFailing": ["auth_unavailable"],
            "ApiGatewayFirstTokenDeadlinesSustained": ["ttft_deadline"],
        }

    def test_the_limit_in_the_text_is_the_api_gateways_own(self) -> None:
        source = (RULES_DIRECTORY.parent / "api-gateway" / "api_gateway" / "tunnel.py").read_text(
            encoding="utf-8"
        )
        limit = re.search(r"^MAX_CONCURRENT_REQUESTS\b[^=]*= *([\d_]+)", source, re.MULTILINE)
        assert limit is not None
        rule = _rules_of("api-gateway.yaml")["ApiGatewayConcurrentRequestLimitReached"]
        assert f"{int(limit.group(1))} requests at once" in rule["annotations"]["description"]


class TestModelServingRules:
    def _rules(self) -> dict[str, dict]:
        return _rules_of("model-serving.yaml")

    def test_the_kv_cache_rule_reads_refusals_and_skips_models_with_a_reading(self) -> None:
        expression = self._rules()["ModelKvCacheUsageMissing"]["expr"]
        assert "onprem_ai_api_gateway_backend_kv_cache_poll_failures_total" in expression
        assert "unless on (routing_model_id)" in expression
        assert "onprem_ai_api_gateway_backend_kv_cache_utilization" in expression

    def test_the_stale_status_rule_reads_the_report_age_series(self) -> None:
        expression = self._rules()["ModelStatusStale"]["expr"]
        assert "onprem_ai_control_plane_inference_service_replica_report_age_seconds > 180" in expression

    def test_the_slow_health_check_rule_compares_before_joining(self) -> None:
        """``*`` binds tighter than ``>``: without the parentheses the join would
        multiply the threshold, and the rule would compare against 5 times 1."""
        expression = self._rules()["ModelHealthCheckSlow"]["expr"]
        assert "(onprem_ai_inference_service_replica_health_check_duration_seconds > 5)" in (
            expression
        )

    def test_the_vram_rule_compares_measured_use_with_the_allocation(self) -> None:
        """The node's per-process use, summed per replica and GPU, against the
        allocation the control plane writes; the series names are pinned beside
        their writers so a rename on either side fails here, not silently."""
        from control_plane.node_liveness_series import REPLICA_GPU_VRAM_ALLOCATED_SERIES

        expression = self._rules()["ModelVramAboveAllocated"]["expr"]
        assert REPLICA_GPU_VRAM_ALLOCATED_SERIES in expression
        assert "onprem_ai_inference_service_replica_gpu_vram_used_bytes" in expression
        # Several processes of one replica on one GPU add up before the comparison.
        assert (
            "sum by (inference_node_id, inference_service_replica_id, routing_model_id, gpu_uuid)"
            in expression
        )
        # Every control-plane backend instance writes the same allocation.
        assert "max by (inference_service_replica_id, gpu_uuid, display_name)" in expression
        assert "on (inference_service_replica_id, gpu_uuid) group_left (display_name)" in (
            expression
        )
        assert expression.rstrip().endswith("> 0")

    def test_the_machine_restart_stop_rule_reads_the_series_the_control_plane_writes(
        self,
    ) -> None:
        """The replica the inference node stopped after repeated machine restarts pages
        while it stays stopped, from the series the liveness push writes for it."""
        from control_plane.node_liveness_series import (
            REPLICA_STOPPED_AFTER_MACHINE_RESTARTS_SERIES,
        )

        rule = self._rules()["ModelStoppedAfterMachineRestarts"]
        assert rule["expr"].strip() == f"{REPLICA_STOPPED_AFTER_MACHINE_RESTARTS_SERIES} == 1"
        assert rule["labels"]["severity"] == "critical"
        description = rule["annotations"]["description"]
        assert "{{ $labels.display_name }}" in description
        # The next step and where it lives.
        assert "restart the model or deploy it" in description
        assert "Servers page" in description
        assert "error report" in description

    def test_the_upstream_error_rule_reads_real_traffic_by_model(self) -> None:
        expression = self._rules()["ModelRequestErrorsSustained"]["expr"]
        assert 'outcome="failed"' in expression
        assert 'status_class="5xx"' in expression
        assert "> 0.1" in expression


class TestInferenceNodeEventRules:
    """The rules born of the event that blocked a node's error reports for fifteen
    hours while it logged the same error every five seconds and nothing alerted."""

    def _rules(self) -> dict[str, dict]:
        return _rules_of("inference-node-events.yaml")

    def test_the_delivery_rules_read_the_age_of_the_oldest_event_not_the_count(self) -> None:
        rules = self._rules()
        for name, threshold in (
            ("InferenceNodeEventsDelayed", "> 600"),
            ("InferenceNodeEventsStuck", "> 3600"),
        ):
            expression = rules[name]["expr"]
            assert "event_stream_oldest_undelivered_age_seconds" in expression, name
            assert threshold in expression, name
            assert "undelivered_events" not in expression, name
            # Per stream: one stuck kind is its own alert.
            assert "payload_kind" in expression, name

    def test_the_delivery_rules_fire_only_while_the_node_reports_a_failing_delivery(self) -> None:
        """The age alone is not a fault: a node of a release before the heartbeat
        carried the control plane's cursors learns that an event arrived only at its
        next handshake, so on a connection that stays up its sent events age while
        everything works. The age alone alerted on a healthy node."""
        rules = self._rules()
        for name in ("InferenceNodeEventsDelayed", "InferenceNodeEventsStuck"):
            expression = " ".join(rules[name]["expr"].split())
            assert (
                "and on (inference_node_id, payload_kind) "
                "max by (inference_node_id, payload_kind) "
                "( onprem_ai_inference_node_event_stream_delivery_failing ) == 1"
            ) in expression, name

    def test_the_delivery_rules_skip_a_node_the_control_plane_does_not_hear_from(self) -> None:
        """A lost node's events cannot move; InferenceNodeLost already answers for it."""
        rules = self._rules()
        for name in ("InferenceNodeEventsDelayed", "InferenceNodeEventsStuck"):
            assert "onprem_ai_control_plane_inference_node_connected == 1" in rules[name]["expr"], name

    def test_the_stuck_rule_is_critical_and_the_early_one_a_warning(self) -> None:
        rules = self._rules()
        assert rules["InferenceNodeEventsStuck"]["labels"]["severity"] == "critical"
        assert rules["InferenceNodeEventsDelayed"]["labels"]["severity"] == "warning"

    def test_the_set_aside_rule_fires_on_growth(self) -> None:
        expression = self._rules()["InferenceNodeEventSetAside"]["expr"]
        assert "delta(onprem_ai_inference_node_event_stream_set_aside_events[30m])" in expression

    def test_the_payload_kinds_are_the_ones_the_node_writes(self) -> None:
        """A kind the node adds must get its operator name here, or the alert
        would show the raw kind."""
        source = NODE_EVENTS_SOURCE.read_text(encoding="utf-8")
        written = set(re.findall(r'PayloadKind\w+\s*=\s*"([a-z-]+)"', source))
        assert written == set(PAYLOAD_KIND_OPERATOR_NAMES)

    def test_every_payload_kind_reads_as_its_operator_name(self) -> None:
        for name, rule in self._rules().items():
            description = rule["annotations"]["description"]
            for kind, operator_name in PAYLOAD_KIND_OPERATOR_NAMES.items():
                assert f'eq $labels.payload_kind "{kind}" }}}}{operator_name}' in description, (
                    name,
                    kind,
                )

    def test_every_rule_names_the_machine_by_its_display_name(self) -> None:
        for name, rule in self._rules().items():
            assert "{{ $labels.display_name }}" in rule["annotations"]["description"], name
            assert "group_left (display_name)" in rule["expr"], name

    def test_no_internal_vocabulary_reaches_the_operator(self) -> None:
        for name, rule in self._rules().items():
            text = _operator_text(rule).lower()
            for internal in ("set_aside", "sequence", "payload"):
                assert internal not in re.sub(r"\{\{.*?\}\}", " ", text), (name, internal)

    def test_the_set_aside_rule_names_the_error_report_to_send(self) -> None:
        """A set-aside event is a defect: the operator hands support the error
        report, by its id."""
        description = self._rules()["InferenceNodeEventSetAside"]["annotations"]["description"]
        assert "error report id" in description


class TestInferenceNodeServiceRules:
    def _rules(self) -> dict[str, dict]:
        return _rules_of("inference-node-service.yaml")

    def test_the_error_rate_rule_would_have_fired_on_the_incident(self) -> None:
        """The incident logged 12 errors a minute; the threshold sits well below it."""
        expression = self._rules()["InferenceNodeErrorLogRateHigh"]["expr"]
        assert 'onprem_ai_inference_node_log_records_total{level="ERROR"}' in expression
        assert "* 60 > 5" in expression

    def test_the_restart_rule_counts_process_starts(self) -> None:
        expression = self._rules()["InferenceNodeServiceRestartLoop"]["expr"]
        assert "changes(onprem_ai_inference_node_process_start_time_seconds[1h])" in expression
        assert ">= 3" in expression

    def test_every_rule_names_the_machine_by_its_display_name(self) -> None:
        for name, rule in self._rules().items():
            assert "{{ $labels.display_name }}" in rule["annotations"]["description"], name

    def test_the_restart_loop_names_the_error_report_to_send(self) -> None:
        description = self._rules()["InferenceNodeServiceRestartLoop"]["annotations"][
            "description"
        ]
        assert "error report id" in description

    def test_the_machine_restart_rule_fires_from_the_first_restart(self) -> None:
        """From the series the liveness push writes per node: the machine restarts of
        its open streak, which carries the display name itself."""
        from control_plane.node_liveness_series import MACHINE_RESTART_STREAK_SERIES

        rule = self._rules()["InferenceNodeMachineRestarted"]
        assert rule["expr"].strip() == f"{MACHINE_RESTART_STREAK_SERIES} >= 1"
        assert rule["for"] == "0m"
        assert rule["labels"]["severity"] == "critical"
        description = rule["annotations"]["description"]
        assert "Error reports page" in description
        assert "error report id" in description


class TestMachineRestartRulesOnTheTimeline:
    def test_the_machine_restart_rules_stay_off_the_timeline(self) -> None:
        """The timeline draws both incidents from their records (the streak's error
        report and the replica's FAILED event), with the count, the model and the
        error report; the alerts on it would draw each incident twice."""
        from control_plane.service_uptime_timeline import ALERT_TIMELINE_ENTRIES

        assert "InferenceNodeMachineRestarted" not in ALERT_TIMELINE_ENTRIES
        assert "ModelStoppedAfterMachineRestarts" not in ALERT_TIMELINE_ENTRIES


class TestEverySeriesExists:
    def test_every_series_a_rule_reads_is_in_the_metrics_contract(self) -> None:
        """A rule over a series nobody writes never fires. Every ``onprem_ai_`` family a
        rule reads is one ``contracts/metrics.md`` lists, and that contract is held to
        the writers' sources by ``test_metrics_contract.py``."""
        contract = (CONTROL_PLANE_DIRECTORY.parents[1] / "contracts" / "metrics.md").read_text(
            encoding="utf-8"
        )
        families = set(re.findall(r"^\| `(onprem_ai_[a-z_]+)` \|", contract, re.MULTILINE))
        for file_name, rule in _load_rules():
            for name in re.findall(r"\bonprem_ai_[a-z0-9_]+", str(rule["expr"])):
                assert name in families, (file_name, rule["alert"], name)


class TestCertificateRules:
    """The certificates the control plane cannot renew itself warn at 30 days and
    page at 7, over the expiry series the control plane writes
    (control_plane/certificate_expiry_series.py), and each names where the fix is."""

    def test_each_certificate_kind_has_a_30_and_a_7_day_rule(self) -> None:
        rules = _rules_of("certificates.yaml")
        for kind in ("Root", "Uploaded", "Provisioned"):
            warning = rules[f"Certificate{kind}ExpiringWithin30Days"]
            critical = rules[f"Certificate{kind}ExpiringWithin7Days"]
            assert warning["labels"]["severity"] == "warning"
            assert critical["labels"]["severity"] == "critical"
            assert "< 30 * 86400" in warning["expr"]
            assert "< 7 * 86400" in critical["expr"]
            for rule in (warning, critical):
                assert "onprem_ai_control_plane_certificate_not_valid_after_seconds" in rule["expr"]
                assert "last_over_time(" in rule["expr"]

    def test_every_rule_names_where_the_fix_lives(self) -> None:
        for name, rule in _rules_of("certificates.yaml").items():
            description = rule["annotations"]["description"]
            assert "Configuration → Security → Certificates" in description or "tls/" in description, name
        provisioned = _rules_of("certificates.yaml")["CertificateProvisionedExpiringWithin30Days"]
        assert "TLS_CERTIFICATE_FILE" in provisioned["annotations"]["description"]

    def test_the_series_labels_the_rules_select_are_the_ones_written(self) -> None:
        from control_plane.certificate_expiry_series import (
            SERIES,
            CertificateExpiry,
            certificate_expiry_lines,
        )
        from datetime import UTC, datetime

        [line] = certificate_expiry_lines(
            [
                CertificateExpiry(
                    certificate="public",
                    endpoint="edge-control-plane",
                    source="uploaded",
                    sha256_fingerprint="ab" * 32,
                    not_valid_after=datetime(2030, 1, 1, tzinfo=UTC),
                )
            ]
        )
        assert line.startswith(SERIES + '{certificate="public",endpoint="edge-control-plane",')
        assert 'source="uploaded"' in line
        assert line.endswith(" 1893456000")


class TestControlPlaneRequestRules:
    """The refused-request alerts read the series the control plane writes
    (control_plane/refused_request_series.py), with the labels it writes, and keep
    API from MCP and authenticated from anonymous apart."""

    def _rules(self) -> dict[str, dict]:
        return _rules_of("control-plane-requests.yaml")

    def test_every_rule_reads_the_series_summed_over_instances(self) -> None:
        from control_plane.refused_request_series import SERIES

        for name, rule in self._rules().items():
            expression = rule["expr"]
            assert f"increase({SERIES}{{" in expression, name
            assert expression.lstrip().startswith("sum by ("), name
            # Summed over the instances: never grouped by the instance label.
            assert "cp_backend_instance_id" not in expression, name

    def test_the_selected_labels_are_the_ones_written(self) -> None:
        """Every label and value a rule selects on is one the counter writes."""
        written = {
            "caller": {"ui", "api", "mcp"},
            "authentication": {"authenticated", "unauthenticated", "rejected"},
            "status_class": {"4xx", "5xx"},
        }
        for name, rule in self._rules().items():
            for label, operator, value in re.findall(
                r'(\w+)(=~|=)"([^"]*)"', rule["expr"]
            ):
                assert label in written, (name, label)
                values = set(value.split("|")) if operator == "=~" else {value}
                assert values <= written[label], (name, label, value)
            for grouped in re.findall(r"sum by \(([^)]*)\)", rule["expr"]):
                for label in grouped.split(","):
                    assert label.strip() in {"caller", "route"}, (name, grouped)

    def test_api_and_mcp_and_anonymous_are_apart(self) -> None:
        rules = self._rules()
        assert 'caller="api",authentication="authenticated",status_class="4xx"' in (
            rules["ControlPlaneRequestsRefusedForApiKey"]["expr"]
        )
        assert ">= 5" in rules["ControlPlaneRequestsRefusedForApiKey"]["expr"]
        assert 'caller="mcp",authentication="authenticated",status_class="4xx"' in (
            rules["ControlPlaneRequestsRefusedForAgent"]["expr"]
        )
        assert rules["ControlPlaneRequestsRefusedForAgent"]["labels"]["severity"] == "info"
        assert ">= 100" in rules["ControlPlaneRequestsRefusedForAgentSustained"]["expr"]
        assert 'caller="mcp",authentication="authenticated",status_class="5xx"' in (
            rules["ControlPlaneRequestsFailingForAgent"]["expr"]
        )
        assert 'caller=~"ui|api",authentication="authenticated",status_class="5xx"' in (
            rules["ControlPlaneRequestsFailing"]["expr"]
        )
        assert rules["ControlPlaneRequestsFailingSustained"]["labels"]["severity"] == "critical"
        assert 'authentication="unauthenticated"' in rules["ControlPlaneRequestsAnonymous"]["expr"]
        assert rules["ControlPlaneRequestsAnonymous"]["labels"]["severity"] == "info"
        assert rules["ControlPlaneRequestsAnonymousHigh"]["labels"]["severity"] == "warning"
        assert 'authentication="rejected"' in rules["ControlPlaneRequestsRejectedCredentials"]["expr"]
        assert (
            rules["ControlPlaneRequestsRejectedCredentialsHigh"]["labels"]["severity"]
            == "critical"
        )

    def test_the_credential_rules_point_at_the_audit_log(self) -> None:
        for name in (
            "ControlPlaneRequestsAnonymous",
            "ControlPlaneRequestsAnonymousHigh",
            "ControlPlaneRequestsRejectedCredentials",
            "ControlPlaneRequestsRejectedCredentialsHigh",
        ):
            description = self._rules()[name]["annotations"]["description"]
            assert "audit log" in description, name
            assert "source address" in description, name

    def test_the_failure_rules_name_the_error_reports(self) -> None:
        for name in (
            "ControlPlaneRequestsFailing",
            "ControlPlaneRequestsFailingSustained",
            "ControlPlaneRequestsFailingForAgent",
        ):
            assert "Error reports" in self._rules()[name]["annotations"]["description"], name
