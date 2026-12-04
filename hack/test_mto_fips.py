"""Test failure propagation in the e2e runner used by FIPS and non-FIPS jobs.

Run: python3 -m unittest discover -s hack -p test_mto_fips.py
Cluster provisioning and node FIPS checks are owned by openshift/release.
"""
from pathlib import Path
import subprocess
import tempfile
import unittest


RUNNER = Path(__file__).with_name("test-mto-e2e.sh").resolve()


class MTOE2ERunnerTest(unittest.TestCase):
    def test_deployment_modes_and_failures(self):
        for olm, direct in ((0, 0), (1, 0), (2, 0), (0, 1)):
            with self.subTest(olm=olm, direct=direct), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                deploy = root / "hack/deploy-and-e2e.sh"
                deploy.parent.mkdir()
                deploy.write_text(
                    '#!/bin/bash\n'
                    'printf "%s %s\\n" "$USE_OLM" "$CLEANUP" >> calls\n'
                    f'if [[ "$USE_OLM" == true ]]; then exit {olm}; else exit {direct}; fi\n'
                )
                deploy.chmod(0o755)
                result = subprocess.run(["bash", str(RUNNER)], cwd=root)
                self.assertEqual(result.returncode, olm or direct)
                expected = ["true true"] if olm else ["true true", "false true"]
                self.assertEqual((root / "calls").read_text().splitlines(), expected)


if __name__ == "__main__":
    unittest.main()
