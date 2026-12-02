"""aider_settings_agent.py: Harbor's Aider agent with the run's sampling settings.

Required for comparable runs: Harbor's own Aider adapter passes only the endpoint and key, so Aider 0.86.2
sends its default for an unknown model (temperature 0, no top_p, no reasoning setting), whatever the run's
settings say. This agent adds the settings from ACB_AIDER_EXTRA_PARAMS (a JSON object, for example
{"temperature": 1.0, "top_p": 0.95, "extra_body": {"reasoning_effort": "high"}}) to Aider's
"aider/extra_params" model settings. Aider merges extra_params into every request after setting its own
temperature, so these values are the ones the engine gets.

Use: harbor run -a aider_settings_agent:AiderWithSettings ... with this file's directory on PYTHONPATH and
ACB_AIDER_EXTRA_PARAMS in the environment of the harbor process. Check the first requests through
usage_proxy.py or the engine log before relying on it.
"""
import json
import os

from harbor.agents.installed.aider import Aider

_SETUP = ('settings_path=$(mktemp /tmp/aider-model-settings.XXXXXX) || exit $?; '
          'trap \'rm -f "$settings_path"\' EXIT; '
          'printf \'%s\' "$AIDER_API_KEY_SETTINGS" > "$settings_path" || exit $?; ')


class AiderWithSettings(Aider):
    async def exec_as_agent(self, environment, *args, **kwargs):
        extra = json.loads(os.environ.get("ACB_AIDER_EXTRA_PARAMS") or "{}")
        command = kwargs.get("command", args[0] if args else None)
        if extra and command and "aider --yes " in command:
            env = dict(kwargs.get("env") or {})
            if env.get("AIDER_API_KEY_SETTINGS"):
                settings = json.loads(env["AIDER_API_KEY_SETTINGS"])
                for entry in settings:
                    if entry.get("name") == "aider/extra_params":
                        entry.setdefault("extra_params", {}).update(extra)
                        break
                else:
                    settings.append({"name": "aider/extra_params", "extra_params": extra})
            else:
                settings = [{"name": "aider/extra_params", "extra_params": extra}]
                command = command.replace("aider --yes ", _SETUP + 'aider --yes --model-settings-file="$settings_path" ', 1)
            env["AIDER_API_KEY_SETTINGS"] = json.dumps(settings)
            kwargs["env"] = env
            if "command" in kwargs:
                kwargs["command"] = command
            else:
                args = (command,) + tuple(args[1:])
        return await super().exec_as_agent(environment, *args, **kwargs)
