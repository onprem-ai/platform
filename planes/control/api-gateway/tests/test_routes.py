"""The API gateway's public HTTP paths, asserted so they cannot drift back.

The control plane owns `/api/v1/*`; the gateway answers on a different port, and a shared
origin proxies `/api` to the control plane. A gateway path written under that prefix would
therefore answer with the control plane's 404 rather than running inference, which is how
`/api/v1/inference/<id>/...` came to be wrong twice over: it read as a control-plane API and
it did not resolve where an operator pasted it.

Every path here is listed with the rule that selects a replica for it. A new path added
without one of those two rules is a routing gap wearing a working URL.
"""

from api_gateway.main import app


def _gateway_paths() -> set[str]:
    return {str(getattr(route, "path_format", route.path)) for route in app.routes}


def test_the_documented_public_surface_is_exactly_this() -> None:
    assert {
        path
        for path in _gateway_paths()
        if not path.startswith(("/openapi", "/docs", "/redoc"))
    } == {
        # Selected by the `model` value in the request body.
        "/v1/{operation_path}",
        # The names this gateway can currently route.
        "/v1/models",
        # Debugging, and a service with no model name: addressed by inference service id
        # (the gateway selects the replica) or by replica id (no selection), with the
        # container and port the request goes to.
        "/_debug/services/{inference_service_id}/{container}/{port}/{inference_path}",
        "/_debug/replicas/{inference_service_replica_id}/{container}/{port}/{inference_path}",
        # Selected by the model name at the head of the path: the ingress for APIs a
        # body cannot describe (multipart, binary, custom JSON). Registered last, so
        # the gateway's own first segments win over a model of the same name.
        "/{routing_model_id}/{passthrough_path}",
        "/healthz",
    }


def test_the_gateway_serves_nothing_under_the_control_plane_api_prefix() -> None:
    assert sorted(path for path in _gateway_paths() if path.startswith("/api")) == []


def test_model_name_routing_only_accepts_post() -> None:
    """The name is in the body, so a request that carries none cannot be routed.

    `GET /v1/models` is the exception because it asks for names rather than using one, and
    it is answered by the gateway instead of forwarded.
    """
    routes = {
        str(getattr(route, "path_format", route.path)): sorted(
            method for method in route.methods if method != "HEAD"
        )
        for route in app.routes
    }
    assert routes["/v1/{operation_path}"] == ["POST"]
    assert routes["/v1/models"] == ["GET"]


def test_the_debug_paths_are_matched_before_a_model_name_at_the_head_of_the_path() -> None:
    """A model deployed under the name ``_debug`` must not capture the debug paths."""
    order = [str(getattr(route, "path_format", route.path)) for route in app.routes]
    passthrough = order.index("/{routing_model_id}/{passthrough_path}")
    assert all(
        order.index(path) < passthrough for path in order if path.startswith("/_debug/")
    )
    assert sum(path.startswith("/_debug/") for path in order) == 2


async def test_a_path_the_gateway_has_no_route_for_is_a_404_naming_the_gateway() -> None:
    """Not a model's answer and not a failure: the gateway says it has no such route,
    in the client's error shape, and writes no error report."""
    import httpx

    from api_gateway import main

    transport = httpx.ASGITransport(app=main.app)
    async with httpx.AsyncClient(transport=transport, base_url="http://gateway") as client:
        missing = await client.get("/v1/chat/completions")
        nothing = await client.get("/")

    assert missing.status_code == 404
    assert "The API gateway has no GET route for /v1/chat/completions" in missing.json()["error"]["message"]
    assert "not from an inference engine" in missing.json()["error"]["message"]
    assert nothing.status_code == 404
    error = nothing.json()["error"]
    assert error["code"] == "no_such_route"
    assert "The API gateway has no route for /" in error["message"]
    assert "error_report_id" not in error
