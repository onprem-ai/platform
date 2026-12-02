"""The JEV cards' decisions middleware: requests, the decision prompt, the arithmetic,
and the middleware vLLM loads.

The middleware is a deploy profile's container file
(``container-files/decisions_middleware.py``), loaded
here from the card the way vLLM loads it: by file, with nothing but the libraries the
vLLM image carries. Both JEV cards ship the same file. The numbers are pinned against
what the JEV-27B-VL model card publishes for its own example, computed from engine
log-probabilities captured on the dev node.
"""

import importlib.util
import json
import math
import sys

import pytest
from tests.control_plane.catalog_test_support import DEPLOY_PROFILE_FIXTURES

_CATALOG = DEPLOY_PROFILE_FIXTURES / "rtx6k"
_DECISION_HEAD = _CATALOG / "jev-27b-vl/container-files/decision-head.json"


def _load_middleware():
    path = _CATALOG / "jev-27b-vl/container-files/decisions_middleware.py"
    spec = importlib.util.spec_from_file_location("decisions_middleware", path)
    module = importlib.util.module_from_spec(spec)
    sys.modules["decisions_middleware"] = module
    spec.loader.exec_module(module)
    return module


middleware = _load_middleware()
RAW_DECISION_TEMPLATE = middleware.RAW_DECISION_TEMPLATE
ChoiceQuestion = middleware.ChoiceQuestion
DecisionParameters = middleware.DecisionParameters
EngineAnswerError = middleware.EngineAnswerError
PredicateQuestion = middleware.PredicateQuestion
ScoreQuestion = middleware.ScoreQuestion
answer = middleware.answer
engine_request = middleware.engine_request
option_probabilities = middleware.option_probabilities
parse_decision_request = middleware.parse_decision_request


def test_both_jev_cards_ship_the_same_middleware() -> None:
    assert (_CATALOG / "jev-9b/container-files/decisions_middleware.py").read_bytes() == (
        _CATALOG / "jev-27b-vl/container-files/decisions_middleware.py"
    ).read_bytes()


def _parameters() -> DecisionParameters:
    document = json.loads(_DECISION_HEAD.read_text(encoding="utf-8"))
    return DecisionParameters.model_validate(
        {
            "module": "jev-27b-vl-decision",
            "prompt_protocol": document["prompt_protocol"],
            "verbalizers": document["verbalizers"],
            "verbalizer_token_ids": document["verbalizer_token_ids"],
            "bias": document["bias"],
            "kinds": document["kinds"],
        }
    )


def _engine_answer(logprobs_by_token_id: dict[int, float]) -> dict:
    return {
        "choices": [
            {
                "logprobs": {
                    "content": [
                        {
                            "token": "token_id:0",
                            "logprob": 0.0,
                            "top_logprobs": [
                                {"token": f"token_id:{token_id}", "logprob": logprob}
                                for token_id, logprob in logprobs_by_token_id.items()
                            ],
                        }
                    ]
                }
            }
        ]
    }


# --- the request ------------------------------------------------------------------------


def test_a_request_with_every_question_type_parses() -> None:
    request = parse_decision_request(
        {
            "model": "jev-27b-vl",
            "input": [
                {
                    "role": "user",
                    "content": [
                        {"type": "input_text", "text": "Photo:"},
                        {"type": "input_image", "image_url": "data:image/png;base64,aGVsbG8="},
                    ],
                }
            ],
            "questions": [
                {"type": "predicate", "instructions": "Is it red?", "name": "red"},
                {"type": "choice", "instructions": "Which?", "choices": [{"value": "a"}, {"value": True}]},
                {"type": "score", "instructions": "How?", "levels": [{"label": "low"}, {"label": "high"}]},
            ],
        }
    )
    assert [type(question).__name__ for question in request.questions] == [
        "PredicateQuestion",
        "ChoiceQuestion",
        "ScoreQuestion",
    ]


@pytest.mark.parametrize(
    ("questions", "refusal"),
    [
        ([{"type": "choice", "instructions": "q", "choices": [{"value": str(i)} for i in range(17)]}],
         "at most 16 values; 17 were sent"),
        ([{"type": "choice", "instructions": "q", "choices": [{"value": "a"}, {"value": "a"}]}],
         "every choice value must be distinct"),
        ([{"type": "choice", "instructions": "q", "choices": [{"value": "a\nb"}, {"value": "c"}]}],
         "one line"),
        ([{"type": "score", "instructions": "q", "levels": [{"label": str(i)} for i in range(7)]}],
         "at most 6 levels; 7 were sent"),
        ([{"type": "summary", "instructions": "q"}], "questions.0"),
        ([], "questions"),
    ],
)
def test_a_question_the_model_cannot_answer_is_refused_with_the_reason(questions, refusal) -> None:
    with pytest.raises(ValueError, match="does not fit the Decisions API") as raised:
        parse_decision_request({"model": "m", "input": "x", "questions": questions})
    assert refusal in str(raised.value)


def test_an_external_image_url_is_refused() -> None:
    with pytest.raises(ValueError) as raised:
        parse_decision_request(
            {
                "model": "m",
                "input": [{"role": "user", "content": [{"type": "input_image", "image_url": "https://example.com/a.png"}]}],
                "questions": [{"type": "predicate", "instructions": "q"}],
            }
        )
    assert "external URLs are not fetched" in str(raised.value)


def test_a_string_and_a_boolean_with_the_same_text_are_distinct_values() -> None:
    request = parse_decision_request(
        {
            "model": "m",
            "input": "x",
            "questions": [{"type": "choice", "instructions": "q", "choices": [{"value": "true"}, {"value": True}]}],
        }
    )
    assert len(request.questions[0].choices) == 2


# --- the engine request -----------------------------------------------------------------


def test_a_choice_becomes_one_decision_module_request_restricted_to_its_labels() -> None:
    parameters = _parameters()
    request = parse_decision_request(
        {
            "model": "jev-27b-vl",
            "input": "Customer: my card was charged twice for one coffee.",
            "questions": [
                {
                    "type": "choice",
                    "instructions": "Which team should handle this?",
                    "choices": [{"value": "billing"}, {"value": "shipping"}, {"value": "tech support", "description": "bugs"}],
                }
            ],
        }
    )
    body = engine_request(request, request.questions[0], parameters)
    assert body["model"] == "jev-27b-vl-decision"
    assert body["chat_template"] == RAW_DECISION_TEMPLATE
    assert (body["max_tokens"], body["temperature"], body["top_k"], body["top_p"]) == (1, 1.0, 0, 1.0)
    choice = parameters.kinds["choice"]
    assert body["allowed_token_ids"] == parameters.verbalizer_token_ids[choice.first_slot : choice.first_slot + 3]
    prompt = "".join(part["text"] for part in body["messages"][0]["content"])
    assert prompt == (
        "[kind] choice\n[state] Customer: my card was charged twice for one coffee.\n"
        "[question] Which team should handle this?\n[options]\n"
        "A) billing\nB) shipping\nC) tech support: bugs\n[decision]:"
    )


def test_images_keep_their_place_in_the_input() -> None:
    request = parse_decision_request(
        {
            "model": "m",
            "input": [{"role": "user", "content": [
                {"type": "input_text", "text": "Photo: "},
                {"type": "input_image", "image_url": "data:image/png;base64,aGVsbG8="},
            ]}],
            "questions": [{"type": "predicate", "instructions": "Is it red?"}],
        }
    )
    content = engine_request(request, request.questions[0], _parameters())["messages"][0]["content"]
    assert [part["type"] for part in content] == ["text", "text", "image_url", "text"]
    assert content[2]["image_url"]["url"] == "data:image/png;base64,aGVsbG8="
    assert content[-1]["text"].endswith("[options]\nfalse\ntrue\n[decision]:")


# --- the arithmetic and the answer --------------------------------------------------------


def test_the_model_cards_choice_example_is_reproduced() -> None:
    parameters = _parameters()
    question = ChoiceQuestion.model_validate(
        {"type": "choice", "instructions": "Which team?", "choices": [{"value": "billing"}, {"value": "shipping"}, {"value": "tech support"}]}
    )
    first = parameters.kinds["choice"].first_slot
    ids = parameters.verbalizer_token_ids[first : first + 3]
    # The log-probabilities JEV-27B-VL returned on the dev node for this module's own
    # request (the model card's example; the card publishes 0.9969, 0.0000, 0.0031).
    probabilities = option_probabilities(
        question,
        parameters,
        _engine_answer({ids[0]: -0.002639859216287732, ids[1]: -12.244827270507812, ids[2]: -5.9401397705078125}),
    )
    assert math.isclose(sum(probabilities), 1.0)
    assert [round(value, 3) for value in probabilities] == [0.997, 0.0, 0.003]
    result = answer(question, probabilities)
    assert result["type"] == "choice" and result["choice"] == "billing"
    assert result["probabilities"][2] == {"value": "tech support", "probability": probabilities[2]}


def test_the_bias_and_the_temperature_are_applied() -> None:
    parameters = _parameters()
    question = PredicateQuestion.model_validate({"type": "predicate", "instructions": "q"})
    noul = parameters.kinds["noul"]
    false_id, true_id = parameters.verbalizer_token_ids[noul.first_slot : noul.first_slot + 2]
    probabilities = option_probabilities(question, parameters, _engine_answer({false_id: -1.0, true_id: -0.5}))
    logit_false = (-1.0 + parameters.bias[noul.first_slot]) / noul.temperature
    logit_true = (-0.5 + parameters.bias[noul.first_slot + 1]) / noul.temperature
    expected_true = 1 / (1 + math.exp(logit_false - logit_true))
    assert math.isclose(probabilities[1], expected_true, rel_tol=1e-12)
    assert answer(question, probabilities) == {"type": "predicate", "probability": probabilities[1]}


def test_a_score_answers_its_own_levels_and_the_expected_level() -> None:
    parameters = _parameters()
    question = ScoreQuestion.model_validate(
        {"type": "score", "instructions": "How urgent?", "name": "urgency",
         "levels": [{"label": "routine"}, {"label": "today"}, {"label": "urgent"}]}
    )
    score = parameters.kinds["score"]
    ids = parameters.verbalizer_token_ids[score.first_slot : score.first_slot + 3]
    probabilities = option_probabilities(question, parameters, _engine_answer({ids[0]: -2.0, ids[1]: -0.3, ids[2]: -1.6}))
    result = answer(question, probabilities)
    assert result["name"] == "urgency"
    assert [entry["label"] for entry in result["probabilities"]] == ["routine", "today", "urgent"]
    assert math.isclose(result["score"], probabilities[1] + 2 * probabilities[2])
    assert result["confidence"] == max(probabilities)


def test_an_option_the_engine_did_not_list_has_no_mass() -> None:
    parameters = _parameters()
    question = PredicateQuestion.model_validate({"type": "predicate", "instructions": "q"})
    true_id = parameters.verbalizer_token_ids[parameters.kinds["noul"].first_slot + 1]
    assert option_probabilities(question, parameters, _engine_answer({true_id: -0.1})) == [0.0, 1.0]


@pytest.mark.parametrize(
    "engine_answer",
    [{"choices": [{"message": {"content": "true"}}]}, {"choices": []}, {}],
)
def test_an_answer_without_log_probabilities_says_how_the_engine_must_run(engine_answer) -> None:
    question = PredicateQuestion.model_validate({"type": "predicate", "instructions": "q"})
    with pytest.raises(EngineAnswerError, match="--logprobs-mode processed_logprobs"):
        option_probabilities(question, _parameters(), engine_answer)


def test_decision_parameters_must_have_one_entry_per_slot() -> None:
    document = json.loads(_DECISION_HEAD.read_text(encoding="utf-8"))
    with pytest.raises(ValueError, match="one entry per slot"):
        DecisionParameters.model_validate(
            {"module": "m", "prompt_protocol": "bare-v1", "verbalizers": document["verbalizers"],
             "verbalizer_token_ids": document["verbalizer_token_ids"][:-1], "bias": document["bias"],
             "kinds": document["kinds"]}
        )


# --- asking the questions -------------------------------------------------------------


async def test_every_question_is_asked_and_answered_with_the_usage_summed() -> None:
    EngineReply, answer_decisions = middleware.EngineReply, middleware.answer_decisions

    parameters = _parameters()
    request = parse_decision_request(
        {
            "model": "jev-27b-vl",
            "input": "x",
            "questions": [
                {"type": "predicate", "instructions": "a?", "name": "first"},
                {"type": "choice", "instructions": "b?", "choices": [{"value": "p"}, {"value": "q"}]},
            ],
        }
    )
    asked: list[dict] = []

    async def ask(body: dict) -> EngineReply:
        asked.append(body)
        ids = body["allowed_token_ids"]
        reply = _engine_answer({ids[0]: -3.0, ids[1]: -0.05})
        reply["usage"] = {"prompt_tokens": 40, "completion_tokens": 1}
        return EngineReply(200, json.dumps(reply).encode())

    result = await answer_decisions(request, parameters, ask)
    assert len(asked) == 2 and all(body["model"] == "jev-27b-vl-decision" for body in asked)
    assert [entry["type"] for entry in result["answers"]] == ["predicate", "choice"]
    assert result["answers"][0]["name"] == "first"
    assert result["answers"][1]["choice"] == "q"
    assert (result["usage"]["input_tokens"], result["usage"]["output_tokens"]) == (80, 2)


async def test_an_engine_refusal_names_the_question_and_keeps_the_engines_body() -> None:
    DecisionFailure, EngineReply, answer_decisions = (
        middleware.DecisionFailure, middleware.EngineReply, middleware.answer_decisions
    )

    request = parse_decision_request(
        {"model": "m", "input": "x", "questions": [{"type": "predicate", "instructions": "a?", "name": "gate"}]}
    )

    async def ask(_body: dict) -> EngineReply:
        return EngineReply(404, b'{"error": "The model `jev-27b-vl-decision` does not exist."}')

    with pytest.raises(DecisionFailure) as raised:
        await answer_decisions(request, _parameters(), ask)
    assert raised.value.status == 502
    assert "question 0 ('gate')" in str(raised.value)
    assert "HTTP 404" in str(raised.value) and "does not exist" in str(raised.value)


# --- the middleware -------------------------------------------------------------------


def _app(engine_handler):
    """A FastAPI app with the middleware added the way vLLM's ``--middleware`` adds a
    function (``app.middleware("http")``), and an engine fake behind it."""
    import httpx
    from fastapi import FastAPI

    app = FastAPI()

    @app.post("/v1/chat/completions")
    async def chat() -> dict:
        return {"passed": "through"}

    app.middleware("http")(middleware.decisions)
    middleware._client = httpx.AsyncClient(
        transport=httpx.MockTransport(engine_handler), base_url="http://engine"
    )
    return app


@pytest.fixture
def configured(monkeypatch):
    monkeypatch.setenv("DECISIONS_MODULE", "jev-27b-vl-decision")
    monkeypatch.setenv("DECISIONS_PARAMETERS_FILE", str(_DECISION_HEAD))
    middleware._parameters = None
    yield
    middleware._parameters = None
    middleware._client = None


async def test_a_decision_request_is_answered_and_other_requests_pass_through(configured) -> None:
    import httpx

    def engine(request):
        body = json.loads(request.content)
        ids = body["allowed_token_ids"]
        return httpx.Response(200, json=_engine_answer({ids[0]: -4.0, ids[1]: -0.02}))

    app = _app(engine)
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://vllm") as client:
        decided = await client.post(
            "/v1/decisions",
            json={"model": "jev-27b-vl", "input": "hi", "questions": [{"type": "predicate", "instructions": "Greeting?"}]},
        )
        passed = await client.post("/v1/chat/completions", json={})
    assert decided.status_code == 200
    assert decided.json()["answers"][0]["probability"] > 0.9
    assert passed.json() == {"passed": "through"}


async def test_an_invalid_decision_request_is_refused_with_the_reason(configured) -> None:
    import httpx

    app = _app(lambda _request: httpx.Response(500))
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://vllm") as client:
        refused = await client.post(
            "/v1/decisions",
            json={"model": "m", "input": "x", "questions": [{"type": "score", "instructions": "q", "levels": [{"label": "a"}]}]},
        )
    assert refused.status_code == 400
    assert refused.json()["error"]["type"] == "invalid_request_error"
    assert "levels" in refused.json()["error"]["message"]


async def test_missing_configuration_is_named(monkeypatch) -> None:
    import httpx

    monkeypatch.delenv("DECISIONS_MODULE", raising=False)
    middleware._parameters = None
    app = _app(lambda _request: httpx.Response(500))
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://vllm") as client:
        refused = await client.post(
            "/v1/decisions",
            json={"model": "m", "input": "x", "questions": [{"type": "predicate", "instructions": "q"}]},
        )
    assert refused.status_code == 500
    assert "DECISIONS_MODULE and DECISIONS_PARAMETERS_FILE" in refused.json()["error"]["message"]
    middleware._client = None
