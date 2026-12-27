"""The nginx directives that say whether the API port takes inference node connections.

Standard library only, like ``control_plane.edge_tls_policy_conf``: the edge proxy's gate
(``planes/control/frontend/edge/test-edge.sh``) renders exactly the text the certificate
writer writes. When the API port takes them is the writer's
(``control_plane.edge_certificate_writer.api_port_takes_inference_nodes``).
"""

#: The file the edge proxy includes where it routes inference node connections
#: (edge/nginx.conf). An edge without it takes them on the API port.
API_PORT_INFERENCE_NODES_FILE = "edge-api-port-inference-nodes.conf"


def api_port_inference_nodes_conf(takes_inference_nodes: bool, node_connect_https_port: int) -> str:
    """The content of ``edge-api-port-inference-nodes.conf``. 443 is the API port's
    listener inside the container, whatever port the machine publishes it on. 421
    (Misdirected Request) is how an inference node tells the wrong port from every other
    refusal (contracts/inference-node-transport.md)."""
    if takes_inference_nodes:
        return (
            "# Rendered by the certificate writer: the API port takes inference node "
            "connections.\n"
        )
    return (
        "# Rendered by the certificate writer: inference nodes have a port of their own.\n"
        "if ($server_port = 443) {\n"
        '    return 421 "This is the port for API clients. Inference nodes connect to port '
        f'{node_connect_https_port} of this control plane machine.";\n'
        "}\n"
    )
