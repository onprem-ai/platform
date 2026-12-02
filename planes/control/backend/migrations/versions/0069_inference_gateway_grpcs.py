"""The inference gateway URL is grpcs:// only.

The inference API tunnel is mutual TLS, and both the control plane and the inference
node refuse a grpc:// URL: a stored one would make every inference node reject every
desired state that carries it. The stored URL keeps its host and port and takes the
grpcs:// scheme; the API gateway serves TLS on the same port.

Revision ID: 0069_inference_gateway_grpcs
Revises: 0068_certificates_join_tokens
Create Date: 2026-10-02
"""

from alembic import op

revision = "0069_inference_gateway_grpcs"
down_revision = "0068_certificates_join_tokens"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute(
        "UPDATE control_plane_settings "
        "SET inference_gateway_url = 'grpcs://' || substr(inference_gateway_url, 8) "
        "WHERE inference_gateway_url LIKE 'grpc://%'"
    )


def downgrade() -> None:
    # The grpc:// scheme no longer exists in any version this downgrades to a schema
    # of; the stored grpcs:// URL stays as it is.
    pass
