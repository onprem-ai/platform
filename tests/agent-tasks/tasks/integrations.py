"""The checks of the tasks in integrations.yaml."""

import datetime as dt

from checks import Asked, Platform, need, says


def model_in_litellm(platform: Platform, _day: dt.date) -> Asked:
    services = platform.get("inference-services/list")["inference_services"]
    model = need(services, "no model is deployed")[0]["routing_model_id"]
    return Asked(
        [
            says("the model, for LiteLLM", f"openai/{model}"),
            says("the address ends with /v1", "/v1"),
            says("a key", "api_key"),
            says("the certificate is trusted", "ssl_verify", "SSL_CERT_FILE"),
        ],
        {"model": model},
    )
