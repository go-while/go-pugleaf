"""Profile regressions for the Python payload in setup.sh. Run on a test host."""
import contextlib
import io
import os
from pathlib import Path
import tempfile
import types
import unittest
from unittest.mock import patch


def load_setup():
    path = Path(__file__).resolve().parents[1] / "setup.sh"
    payload = path.read_text().split("<<'PYTHON'\n", 1)[1].rsplit("\ntry:\n    signal.signal", 1)[0]
    module = types.ModuleType("setup")
    exec(compile(payload, str(path), "exec"), vars(module))
    return module


setup = load_setup()
FLAGS = {"-pure-transit", "-feed", "-maxartsize", "-transit-id-minutes", "-transit-max-ids",
         "-transit-max-articles", "-transit-max-bytes", "-transit-peer-articles",
         "-transit-peer-bytes", "-transit-drain"}
STREAM = {"-transit-takethis-window", "-transit-check-window", "-transit-window-bytes", "-transit-direct"}


def help_output(flags):
    return "".join(f"  {flag} int\n    help\n" for flag in flags)


class ProfileTests(unittest.TestCase):
    def setUp(self):
        scratch = tempfile.TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.settings = dict(version="v0.6.99", hostname="news.example.org", data=str(self.root / "data"),
                             nntp_bind="127.0.0.1", nntp_port=32119, nntps_port=0, tls=[],
                             web_bind="127.0.0.1", web_port=32980, groups="", provider="")

    def pure(self, *answers):
        with patch("builtins.input", side_effect=answers), contextlib.redirect_stdout(io.StringIO()):
            return dict(self.settings, profile="pure-transit", pure=setup.pure_prompt())

    def test_existing_profiles(self):
        for profile in (None, "reader", "transit"):
            with self.subTest(profile=profile):
                cfg = dict(self.settings, groups="comp.test", provider="example")
                if profile:
                    cfg["profile"] = profile
                services, periodic = setup.commands(self.root, cfg)
                names = [name for name, _ in services]
                self.assertEqual(names, ["nntp"] if profile == "transit" else ["web", "nntp"])
                nntp = services[-1][1]
                self.assertFalse(any(arg.startswith(("-pure-transit", "-transit-")) for arg in nntp))
                if profile == "transit":
                    self.assertIn("-history=true", nntp)
                    self.assertIn("-readauth", nntp)
                    self.assertIsNone(periodic)
                else:
                    self.assertEqual(Path(periodic[0][0]).name, "pugleaf-fetcher")

    def test_requires_acknowledgement(self):
        with self.assertRaises(setup.SetupError):
            self.pure("")

    def test_defaults_and_no_disk_jobs(self):
        cfg = self.pure("yes", "", "", "")
        cfg.update(groups="comp.test", transit_expiry_enabled=True)
        setup.save_state(self.root, cfg)
        saved = setup.read_state(self.root)
        with patch.object(setup, "help_text", return_value=help_output(FLAGS)):
            services, periodic = setup.commands(self.root, saved)
        self.assertEqual([name for name, _ in services], ["nntp"])
        self.assertIsNone(periodic)
        self.assertEqual(list(setup.listeners(saved)), [("127.0.0.1", 32119, "nntp")])
        args = services[0][1]
        for flag in ["-pure-transit", "-feed=true", "-transit-id-minutes=2", "-transit-max-ids=4000000",
                     "-transit-max-articles=40000", "-transit-max-bytes=268435456",
                     "-transit-peer-articles=10000", "-transit-peer-bytes=67108864", "-transit-drain=30s"]:
            self.assertIn(flag, args)
        self.assertFalse(any(arg.startswith(("-history=true", "-maxartsize", "-readauth")) for arg in args))

    def test_custom_values_status_and_stop_budget(self):
        cfg = self.pure("y", "0", "5", "2", "n", "2000", "500", "64", "100", "16", "120")
        with patch.object(setup, "help_text", return_value=help_output(FLAGS)):
            args = setup.commands(self.root, cfg)[0][0][1]
        for flag in ["-transit-id-minutes=5", "-maxartsize=2097152", "-transit-max-ids=2000",
                     "-transit-max-articles=500", "-transit-max-bytes=67108864", "-transit-peer-articles=100",
                     "-transit-peer-bytes=16777216", "-transit-drain=120s"]:
            self.assertIn(flag, args)
        output = io.StringIO()
        with contextlib.redirect_stdout(output):
            setup.show_status(self.root, cfg)
        for word in ("Pure Transit", "64 MiB", "16 MiB", "120", "--configure-peers"):
            self.assertIn(word, output.getvalue())
        self.assertNotIn("persistent history", output.getvalue())
        with patch.dict(os.environ, XDG_CONFIG_HOME=str(self.root)), patch.object(setup, "systemctl"):
            setup.install_service(self.root, cfg)
        unit = (self.root / "systemd/user" / setup.UNIT).read_text()
        self.assertIn("TimeoutStopSec=195", unit)

    def test_unsupported_binary_and_invalid_saved_limits(self):
        cfg = self.pure("y", "", "", "")
        for flag in FLAGS - {"-maxartsize"}:
            with self.subTest(flag=flag), patch.object(setup, "help_text", return_value=help_output(FLAGS - {flag})):
                with self.assertRaises(setup.SetupError):
                    setup.commands(self.root, cfg)
        with patch.object(setup, "help_text", return_value=help_output(FLAGS)):
            for bad in (0, -1, True, 2**64, "bad"):
                with self.subTest(bad=bad), self.assertRaises(setup.SetupError):
                    setup.commands(self.root, dict(cfg, pure=dict(cfg["pure"], max_ids=bad)))

    def test_zero_drain_and_optional_article_flag(self):
        cfg = self.pure("y", "", "", "n", "", "", "", "", "", "-1", "0")
        with patch.object(setup, "help_text", return_value=help_output(FLAGS - {"-maxartsize"})):
            self.assertIn("-transit-drain=0s", setup.commands(self.root, cfg)[0][0][1])
            cfg["pure"]["article_mib"] = 2
            with self.assertRaisesRegex(setup.SetupError, "maxartsize"):
                setup.commands(self.root, cfg)

    def test_queue_sizing_guidance(self):
        # A large incoming article can exceed either payload budget even when idle.
        for article, limits, warning in [
            ("65", [""], "64 MiB per peer"),
            ("2", ["n", "", "", "1", "", "4", ""], "1 MiB total"),
            ("2", ["n", "", "", "4", "", "1", ""], "1 MiB per peer"),
            ("64", [""], None),
            ("0", [""], None),
        ]:
            output = io.StringIO()
            with (self.subTest(article=article, limits=limits),
                  patch("builtins.input", side_effect=["y", "", article, *limits]),
                  contextlib.redirect_stdout(output)):
                values = setup.pure_prompt()
                self.assertEqual(values["article_mib"], int(article))
                if warning:
                    self.assertIn("repeatedly deferred", output.getvalue())
                    self.assertIn(warning, output.getvalue().split("Warning:")[-1])
                else:
                    self.assertNotIn("repeatedly deferred", output.getvalue())

    def test_no_fallback_on_bad_manifest_or_server(self):
        cfg = self.pure("y", "", "", "")
        for key in ("id_minutes", "max_mib", "drain", "peer_mib", "article_mib"):
            with self.subTest(key=key), self.assertRaises(setup.SetupError):
                setup.pure_options(dict(cfg, pure=dict(cfg["pure"], **{key: 2**63 - 1})))
        with self.assertRaises(setup.SetupError):
            setup.commands(self.root, dict(cfg, profile="unknown"))
        with (patch.object(setup, "help_text", return_value=help_output({"-feed"})),
              patch.object(setup, "install_service") as install,
              self.assertRaisesRegex(setup.SetupError, "Pure Transit")):
            setup.start_installation(self.root, cfg)
        install.assert_not_called()

    def rolling(self, *answers, flags=FLAGS | STREAM):
        cfg = self.pure("y", "", "", "")
        with (patch("builtins.input", side_effect=answers),
              contextlib.redirect_stdout(io.StringIO())):
            setup.streaming_prompt(cfg, flags)
        return cfg

    def test_batch_is_default_and_old_servers_skip_prompt(self):
        for cfg in (self.pure("y", "", "", ""), self.rolling(""), self.rolling(flags=FLAGS)):
            self.assertNotIn("streaming", cfg)
            for flags in (FLAGS, FLAGS | STREAM):
                with patch.object(setup, "help_text", return_value=help_output(flags)):
                    args = setup.commands(self.root, cfg)[0][0][1]
                self.assertFalse({a.split("=")[0] for a in args} & STREAM)

    def test_rolling_defaults_and_opt_in_direct(self):
        for answers, takes, checks, budget, direct in [
            (["y", "", "", "", ""], 500, 500, 8388608, False),
            (["y", "0", "131073", "131072", "0", "1", "0", str(2**63), "65535", "y"],
             131072, 1, 65535, True),
        ]:
            with self.subTest(direct=direct):
                cfg = self.rolling(*answers)
                setup.save_state(self.root, cfg)
                saved = setup.read_state(self.root)
                with patch.object(setup, "help_text", return_value=help_output(FLAGS | STREAM)):
                    services, periodic = setup.commands(self.root, saved)
                self.assertIsNone(periodic)
                self.assertEqual([s[0] for s in services], ["nntp"])
                args = services[0][1]
                self.assertIn(f"-transit-takethis-window={takes}", args)
                self.assertIn(f"-transit-check-window={checks}", args)
                self.assertIn(f"-transit-window-bytes={budget}", args)
                self.assertEqual("-transit-direct" in args, direct)
                out = io.StringIO()
                with contextlib.redirect_stdout(out):
                    setup.show_status(self.root, saved)
                self.assertIn("Rolling", out.getvalue())
                self.assertIn(f"{budget:,} bytes", out.getvalue())
                self.assertIn("skip CHECK" if direct else f"CHECK {checks}", out.getvalue())
                with patch("builtins.input", return_value="n"), contextlib.redirect_stdout(io.StringIO()):
                    setup.streaming_prompt(saved, FLAGS | STREAM)
                self.assertNotIn("streaming", saved)

    def test_invalid_saved_streaming_values(self):
        cfg = self.rolling("y", "1", "131072", "1", "y")
        with patch.object(setup, "help_text", return_value=help_output(FLAGS | STREAM)):
            for key, bad in [("takes", 0), ("takes", True), ("takes", 131073),
                             ("checks", -1), ("checks", 131073), ("checks", "1"),
                             ("bytes", 0), ("bytes", 2**63), ("direct", "false")]:
                with self.subTest(key=key, bad=bad), self.assertRaises(setup.SetupError):
                    setup.commands(self.root, dict(cfg, streaming={**cfg["streaming"], key: bad}))
            for bad in [None, {}, [], {"direct": True}]:
                with self.subTest(saved=bad), self.assertRaises(setup.SetupError):
                    setup.commands(self.root, dict(cfg, streaming=bad))

    def test_streaming_isolated_and_requires_support(self):
        cfg = self.rolling("y", "", "", "", "y")
        for profile in ("reader", "transit"):
            services, _ = setup.commands(self.root, dict(cfg, profile=profile))
            self.assertFalse({a.split("=")[0] for a in services[-1][1]} & STREAM)
        for flag in STREAM:
            with (self.subTest(flag=flag),
                  patch.object(setup, "help_text", return_value=help_output((FLAGS | STREAM) - {flag})),
                  self.assertRaisesRegex(setup.SetupError, flag)):
                setup.commands(self.root, cfg)

    def test_legacy_launcher_cannot_replace_rolling_launcher(self):
        cfg = self.rolling("y", "", "", "", "y")
        setup.save_state(self.root, cfg)
        raw = setup.json.loads((self.root / "install.json").read_bytes())
        # v0.6.49 validates this field before it overwrites the launcher.
        with self.assertRaises(setup.SetupError):
            setup.version(raw["version"])
        self.assertEqual(setup.read_state(self.root), cfg)
        cfg.pop("streaming")
        setup.save_state(self.root, cfg)
        self.assertEqual(setup.json.loads((self.root / "install.json").read_bytes()), cfg)

    def test_maintenance_is_not_running(self):
        cfg = self.pure("y", "", "", "")
        setup.save_state(self.root, cfg)
        out = io.StringIO()
        with (setup.lock(self.root / "install.lock"), setup.lock(self.root / "runtime.lock"),
              contextlib.redirect_stdout(out)):
            setup.service_request(self.root, start=False)
            with self.assertRaisesRegex(setup.SetupError, "maintenance"):
                setup.service_request(self.root, start=True)
        self.assertIn("maintenance", out.getvalue())
        self.assertNotIn("active", out.getvalue())

    def test_reconfigure_only_stopped_pure_transit(self):
        cfg = self.pure("y", "", "", "")
        script = Path(__file__).resolve().parents[1] / "setup.sh"
        with (patch.object(setup, "help_text", return_value=help_output(FLAGS | STREAM)),
              patch("builtins.input", side_effect=["y", "10", "20", "30", "", "y", "n", "y"]),
              contextlib.redirect_stdout(io.StringIO())):
            for profile in ("reader", "transit"):
                setup.save_state(self.root, dict(cfg, profile=profile))
                with self.assertRaises(setup.SetupError):
                    setup.configure_streaming(self.root, script)
            setup.save_state(self.root, cfg)
            with setup.lock(self.root / "runtime.lock"), self.assertRaises(setup.SetupError):
                setup.configure_streaming(self.root, script)
            self.assertEqual(setup.read_state(self.root), cfg)
            setup.configure_streaming(self.root, script)
            self.assertEqual(setup.read_state(self.root)["streaming"],
                             dict(takes=10, checks=20, bytes=30, direct=False))
            self.assertEqual((self.root / "setup.sh").read_bytes(), script.read_bytes())
            setup.configure_streaming(self.root, script)
            self.assertEqual(setup.read_state(self.root), cfg)

    def test_unsupported_upgrade_does_not_stop_or_migrate(self):
        self.assert_upgrade_blocked(self.pure("y", "", "", ""), {"-feed"})

    def test_unsupported_rolling_upgrade_does_not_stop_or_migrate(self):
        self.assert_upgrade_blocked(self.rolling("y", "", "", "", "y"), FLAGS)

    def assert_upgrade_blocked(self, cfg, flags):
        args = types.SimpleNamespace(data_dir=None, nntp_port=None, web_port=None, nntps_port=None)
        with (patch.object(setup, "systemd_usable", return_value=True),
              patch.object(setup, "systemctl", return_value=types.SimpleNamespace(returncode=0)) as ctl,
              patch.object(setup, "stage_release", return_value=self.root),
              patch.object(setup, "help_text", return_value=help_output(flags)),
              patch.object(setup, "tls_prompt", return_value=([], "")),
              patch.object(setup, "yes", return_value=True),
              patch.object(setup, "snapshot") as snapshot, contextlib.redirect_stdout(io.StringIO())):
            with self.assertRaisesRegex(setup.SetupError, "Pure Transit"):
                setup.upgrade(self.root, Path("setup.sh"), cfg, {"tag_name": "v0.7.0"}, "amd64", args)
            self.assertFalse(any(call.args[0] == "stop" for call in ctl.call_args_list))
            snapshot.assert_not_called()


if __name__ == "__main__":
    unittest.main()
