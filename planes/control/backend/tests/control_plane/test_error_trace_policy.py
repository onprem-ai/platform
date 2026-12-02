"""The error trace policy's pure decision: per shipped default, per field form, the
first-match order, the warnings in the design document's words, and the refusal of a
rule that cannot match (docs/architecture/error-trace-policy.md)."""

import pytest

from control_plane.error_trace_policy import (
    SHIPPED_DEFAULT_RULES,
    WARNING_NO_AUDIT_FOR_REJECTED,
    WARNING_NO_REPORT_FOR_FAILURES,
    WARNING_NO_REPORT_FOR_PAGES,
    WARNING_REPORTS_FOR_ANYONE,
    ErrorTraceRule,
    PathParseError,
    StatusParseError,
    caller_of_path,
    decide_error_traces,
    path_pattern_of,
    rule_problems,
    status_codes_of,
    warnings_of,
)


def rule(**fields) -> ErrorTraceRule:
    values = {
        "caller": "*",
        "authentication": "authenticated",
        "status": "*",
        "path": "*",
        "error_report": True,
        "audit": True,
        "metric": True,
        "log_level": "warning",
    }
    values.update(fields)
    return ErrorTraceRule.model_validate(values)


def decide(stored, caller, authentication, status_code, path="/api/v1/x/get"):
    return decide_error_traces(
        stored,
        caller=caller,
        authentication=authentication,
        status_code=status_code,
        path=path,
    )


class TestShippedDefaults:
    def test_the_defaults_are_the_documents_table(self) -> None:
        assert [
            (
                each.caller,
                each.authentication,
                each.status,
                each.path,
                each.error_report,
                each.audit,
                each.metric,
                each.log_level,
            )
            for each in SHIPPED_DEFAULT_RULES
        ] == [
            ("*", "unauthenticated", "*", "*", False, True, True, "info"),
            ("*", "rejected", "*", "*", False, True, True, "warning"),
            ("mcp", "authenticated", "4xx", "*", False, True, True, "info"),
            ("*", "authenticated", "*", "*", True, True, True, "warning"),
        ]

    @pytest.mark.parametrize("caller", ["ui", "api", "mcp"])
    @pytest.mark.parametrize("status_code", [401, 404, 500])
    def test_an_unauthenticated_request_is_audited_without_a_report(self, caller, status_code) -> None:
        decision = decide([], caller, "unauthenticated", status_code)
        assert (decision.error_report, decision.audit, decision.log_level) == (False, True, "info")
        assert (decision.position, decision.source) == (1, "shipped_default")

    @pytest.mark.parametrize("caller", ["ui", "api", "mcp"])
    def test_a_rejected_credential_is_audited_without_a_report(self, caller) -> None:
        decision = decide([], caller, "rejected", 401)
        assert (decision.error_report, decision.audit, decision.log_level) == (
            False, True, "warning",
        )
        assert decision.position == 2

    @pytest.mark.parametrize("status_code", [400, 404, 409, 422])
    def test_an_agents_4xx_writes_no_report(self, status_code) -> None:
        decision = decide([], "mcp", "authenticated", status_code)
        assert (decision.error_report, decision.audit, decision.position) == (False, True, 3)

    def test_an_agents_5xx_is_reported(self) -> None:
        decision = decide([], "mcp", "authenticated", 500)
        assert (decision.error_report, decision.position) == (True, 4)

    @pytest.mark.parametrize("caller", ["ui", "api"])
    @pytest.mark.parametrize("status_code", [400, 403, 404, 405, 409, 422, 500, 502])
    def test_the_support_email_every_authenticated_page_or_api_failure_is_reported(
        self, caller, status_code
    ) -> None:
        decision = decide([], caller, "authenticated", status_code)
        assert (decision.error_report, decision.audit, decision.metric) == (True, True, True)
        assert decision.position == 4

    def test_every_default_counts_in_the_series(self) -> None:
        assert all(each.metric for each in SHIPPED_DEFAULT_RULES)

    def test_no_default_carries_a_warning(self) -> None:
        """The defaults are the protection; a warning names what a rule gives up of it.
        The unauthenticated and rejected rules give up the report on purpose, which the
        document explains, and are not themselves a cost."""
        assert [warnings_of(each) for each in SHIPPED_DEFAULT_RULES] == [[], [], [], []]


class TestFieldForms:
    def test_an_exact_code(self) -> None:
        stored = [rule(status="403", error_report=False)]
        assert decide(stored, "ui", "authenticated", 403).position == 1
        assert decide(stored, "ui", "authenticated", 404).position == 5

    def test_a_comma_list(self) -> None:
        stored = [rule(status="401, 403", error_report=False)]
        assert decide(stored, "ui", "authenticated", 401).position == 1
        assert decide(stored, "ui", "authenticated", 403).position == 1
        assert decide(stored, "ui", "authenticated", 404).position == 5

    @pytest.mark.parametrize("text", ["4xx", "4XX"])
    def test_a_class(self, text) -> None:
        stored = [rule(status=text, error_report=False)]
        assert decide(stored, "ui", "authenticated", 499).position == 1
        assert decide(stored, "ui", "authenticated", 500).position == 5

    def test_any_status(self) -> None:
        assert status_codes_of("*") >= frozenset(range(400, 600))

    @pytest.mark.parametrize("text", ["", "4x", "abc", "403,", "6xx", "1000", "40 3"])
    def test_an_unparsable_status_is_refused(self, text) -> None:
        with pytest.raises(StatusParseError):
            status_codes_of(text)

    def test_a_path_glob(self) -> None:
        stored = [rule(path="/api/v1/inference-nodes/*", error_report=False)]
        assert decide(stored, "ui", "authenticated", 404, "/api/v1/inference-nodes/list").position == 1
        assert decide(stored, "ui", "authenticated", 404, "/api/v1/inference-nodes/a/b").position == 1
        assert decide(stored, "ui", "authenticated", 404, "/api/v1/error-reports/list").position == 5

    def test_a_glob_matches_its_characters_literally(self) -> None:
        pattern = path_pattern_of("/api/v1/a.b?")
        assert pattern.match("/api/v1/a.bc")
        assert not pattern.match("/api/v1/aXbc")

    @pytest.mark.parametrize("text", ["", "api/v1", "/api/[ab]", "/api v1"])
    def test_an_unparsable_path_is_refused(self, text) -> None:
        with pytest.raises(PathParseError):
            path_pattern_of(text)

    @pytest.mark.parametrize("caller", ["ui", "api", "mcp"])
    def test_a_caller(self, caller) -> None:
        stored = [rule(caller=caller, error_report=False)]
        for other in ("ui", "api", "mcp"):
            # One stored rule shifts the defaults by one: the agent's 4xx default is 4,
            # the authenticated default 5.
            expected = 1 if other == caller else (4 if other == "mcp" else 5)
            assert decide(stored, other, "authenticated", 404).position == expected

    @pytest.mark.parametrize("authentication", ["authenticated", "unauthenticated", "rejected"])
    def test_an_authentication(self, authentication) -> None:
        stored = [rule(authentication=authentication, error_report=False)]
        assert decide(stored, "api", authentication, 404).position == 1

    def test_the_caller_of_a_path(self) -> None:
        assert caller_of_path("/mcp") == "mcp"
        assert caller_of_path("/mcp/flat/") == "mcp"
        assert caller_of_path("/mcpx") == "ui"
        assert caller_of_path("/api/v1/x") == "api"
        assert caller_of_path("/favicon.ico") == "ui"


class TestOrder:
    def test_a_stored_rule_above_a_default_changes_the_outcome(self) -> None:
        stored = [rule(caller="mcp", status="4xx", error_report=True, log_level="error")]
        decision = decide(stored, "mcp", "authenticated", 422)
        assert (decision.error_report, decision.log_level, decision.source) == (True, "error", "stored")

    def test_the_first_match_wins(self) -> None:
        stored = [
            rule(status="404", error_report=False, log_level="off"),
            rule(status="4xx", error_report=True, log_level="error"),
        ]
        assert decide(stored, "ui", "authenticated", 404).log_level == "off"
        assert decide(stored, "ui", "authenticated", 403).log_level == "error"

    def test_a_stored_rule_that_no_longer_parses_decides_nothing(self) -> None:
        broken = ErrorTraceRule.model_construct(
            caller="*", authentication="*", status="nonsense", path="*",
            error_report=False, audit=False, metric=False, log_level="off",
        )
        assert decide([broken], "ui", "authenticated", 404).source == "shipped_default"


class TestWarnings:
    def test_a_report_for_anyone(self) -> None:
        assert warnings_of(rule(authentication="unauthenticated")) == [WARNING_REPORTS_FOR_ANYONE]
        assert warnings_of(rule(authentication="rejected")) == [WARNING_REPORTS_FOR_ANYONE]

    def test_no_report_for_an_authenticated_5xx(self) -> None:
        assert warnings_of(rule(caller="api", status="5xx", error_report=False)) == [
            WARNING_NO_REPORT_FOR_FAILURES
        ]
        assert warnings_of(rule(caller="api", status="4xx", error_report=False)) == []

    def test_no_report_for_the_pages(self) -> None:
        assert warnings_of(rule(caller="ui", status="404", error_report=False)) == [
            WARNING_NO_REPORT_FOR_PAGES
        ]

    def test_no_audit_for_rejected(self) -> None:
        assert warnings_of(
            rule(authentication="rejected", error_report=False, audit=False)
        ) == [WARNING_NO_AUDIT_FOR_REJECTED]

    def test_a_rule_that_gives_up_everything_names_every_cost(self) -> None:
        assert warnings_of(
            rule(caller="*", authentication="*", status="*", error_report=False, audit=False)
        ) == [WARNING_NO_REPORT_FOR_FAILURES, WARNING_NO_REPORT_FOR_PAGES, WARNING_NO_AUDIT_FOR_REJECTED]

    def test_the_warnings_are_the_documents_words(self) -> None:
        assert WARNING_REPORTS_FOR_ANYONE == (
            "This rule writes an error report for requests from anyone who can reach the "
            "control plane. Anyone on the network can then create error reports."
        )
        assert WARNING_NO_REPORT_FOR_FAILURES == (
            "This rule writes no error report when the control plane fails. A customer who "
            "meets the failure has no report to send to support."
        )
        assert WARNING_NO_REPORT_FOR_PAGES == (
            "The control plane's own pages only send what they were built to send. A "
            "failure there is a defect the operator will meet again; without a report, "
            "support cannot see it."
        )
        assert WARNING_NO_AUDIT_FOR_REJECTED == (
            "Attempts with a revoked or unknown credential leave no trace."
        )


class TestRefusedRules:
    def test_a_valid_list_has_no_problems(self) -> None:
        assert rule_problems([rule(status="404"), rule(status="4xx")]) == []

    def test_an_unparsable_field_is_named_with_its_rule(self) -> None:
        problems = rule_problems([rule(status="4x"), rule(path="no-slash")])
        assert [(each.index, each.field) for each in problems] == [(0, "status"), (1, "path")]
        assert "4xx" in problems[0].message

    def test_a_status_that_is_no_failure_is_refused(self) -> None:
        (problem,) = rule_problems([rule(status="200")])
        assert (problem.index, problem.field) == (0, "status")
        assert "not a failure" in problem.message

    @pytest.mark.parametrize(
        ("earlier", "later"),
        [
            ({"status": "4xx"}, {"status": "404"}),
            ({"status": "*"}, {"status": "5xx"}),
            ({"caller": "*"}, {"caller": "mcp"}),
            ({"authentication": "*"}, {"authentication": "rejected"}),
            ({"path": "/api/*"}, {"path": "/api/v1/x/*"}),
            ({"path": "/api/v1/x"}, {"path": "/api/v1/x"}),
            ({"status": "401,403,404"}, {"status": "403"}),
        ],
    )
    def test_a_rule_an_earlier_one_covers_is_unreachable(self, earlier, later) -> None:
        problems = rule_problems([rule(**earlier), rule(**later)])
        assert len(problems) == 1
        assert (problems[0].index, problems[0].field) == (1, None)
        assert "can never match" in problems[0].message
        assert "rule 1" in problems[0].message

    @pytest.mark.parametrize(
        ("earlier", "later"),
        [
            ({"status": "404"}, {"status": "4xx"}),
            ({"caller": "ui"}, {"caller": "api"}),
            ({"path": "/api/v1/x/*"}, {"path": "/api/*"}),
            ({"path": "/api/v1/*/get"}, {"path": "/api/v1/x/get"}),
        ],
    )
    def test_a_narrower_earlier_rule_leaves_the_later_reachable(self, earlier, later) -> None:
        assert rule_problems([rule(**earlier), rule(**later)]) == []

    def test_too_many_rules_are_refused(self) -> None:
        rules = [rule(status=str(400 + index % 100), path=f"/api/{index}") for index in range(101)]
        problems = rule_problems(rules)
        assert problems[0].index is None
