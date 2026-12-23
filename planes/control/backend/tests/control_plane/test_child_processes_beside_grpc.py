"""Children started beside gRPC streams start their program, always (issue #39).

The backend runs on uvloop, which starts a child with fork(); gRPC's fork support then
restarted gRPC's threads in the copy, and about 1 copy in 150 died there. The test runs
in a process of its own: gRPC reads the setting once, when it is imported, and pytest's
event loop is not uvloop.
"""

import subprocess
import sys

_PROGRAM = """
import asyncio, collections
import control_plane
import grpc, uvloop

async def echo(messages, context):
    async for message in messages:
        yield message

async def main():
    server = grpc.aio.server()
    server.add_generic_rpc_handlers((grpc.method_handlers_generic_handler(
        "probe.Echo", {"Stream": grpc.stream_stream_rpc_method_handler(echo)}),))
    port = server.add_insecure_port("127.0.0.1:0")
    await server.start()
    channel = grpc.aio.insecure_channel(f"127.0.0.1:{port}")
    call = channel.stream_stream("/probe.Echo/Stream")()

    async def traffic():
        while True:
            await call.write(b"___probe___")
            await call.read()

    streaming = asyncio.create_task(traffic())
    exits = collections.Counter()
    slots = asyncio.Semaphore(12)

    async def start():
        async with slots:
            child = await asyncio.create_subprocess_exec("/bin/sh", "-c", "exit 0")
            exits[await child.wait()] += 1

    await asyncio.gather(*(start() for _ in range(1000)))
    streaming.cancel()
    await channel.close()
    await server.stop(None)
    print(dict(exits))

uvloop.run(main())
"""


def test_no_child_dies_before_its_program_starts() -> None:
    finished = subprocess.run(
        [sys.executable, "-c", _PROGRAM], capture_output=True, text=True, timeout=120, check=False
    )
    assert finished.returncode == 0, finished.stderr
    assert finished.stdout.strip().splitlines()[-1] == "{0: 1000}", finished.stderr[-2000:]
