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

    def test_unsupported_upgrade_does_not_stop_or_migrate(self):
        cfg = self.pure("y", "", "", "")
        args = types.SimpleNamespace(data_dir=None, nntp_port=None, web_port=None, nntps_port=None)
        with (patch.object(setup, "systemd_usable", return_value=True),
              patch.object(setup, "systemctl", return_value=types.SimpleNamespace(returncode=0)) as ctl,
              patch.object(setup, "stage_release", return_value=self.root),
              patch.object(setup, "help_text", return_value=help_output({"-feed"})),
              patch.object(setup, "tls_prompt", return_value=([], "")),
              patch.object(setup, "yes", return_value=True),
              patch.object(setup, "snapshot") as snapshot, contextlib.redirect_stdout(io.StringIO())):
            with self.assertRaisesRegex(setup.SetupError, "Pure Transit"):
                setup.upgrade(self.root, Path("setup.sh"), cfg, {"tag_name": "v0.7.0"}, "amd64", args)
            self.assertFalse(any(call.args[0] == "stop" for call in ctl.call_args_list))
            snapshot.assert_not_called()


if __name__ == "__main__":
    unittest.main()
