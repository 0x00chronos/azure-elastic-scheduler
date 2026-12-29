#!/usr/bin/env python3
"""Offline SAS signing, authorization scope and AzCopy boundary regression tests."""
import base64
import contextlib
import hashlib
import hmac
import io
import os
import sys
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import Mock, patch
from urllib.error import HTTPError
from urllib.parse import parse_qs, urlencode

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "lib"))
import blob_runtime as br

KEY = bytes(range(64))
BLOBS = ("jdk/17.0.21.1-1/linux-amd64/java.tar.gz", "spark/3.5.0/v1/linux-amd64/spark.tar.gz")


def fixture_sas(permissions, resource="c", **extra):
    fields = {"sv": br.VERSION, "sr": resource, "sp": permissions, "spr": "https",
              "se": (datetime.now(timezone.utc) + timedelta(hours=2)).strftime("%Y-%m-%dT%H:%M:%SZ"),
              "sig": "abc+def/ghi="}
    fields.update(extra)
    return urlencode(fields)


class RuntimeBlobTest(unittest.TestCase):
    def test_signature_format(self):
        # Independent fixed string-to-sign matching Azure's documented field order.
        expires = datetime(2030, 1, 2, 3, 4, 5, tzinfo=timezone.utc)
        token = br.sas_for_blob(KEY, "myaccount", "runtime", BLOBS[0], "rcw", expires)
        q = parse_qs(token)
        canonical = "/blob/myaccount/runtime/jdk/17.0.21.1-1/linux-amd64/java.tar.gz"
        expected_text = "rcw\n\n2030-01-02T03:04:05Z\n" + canonical + "\n\n\nhttps\n2020-12-06\nb\n\n\n\n\n\n\n"
        expected = base64.b64encode(hmac.digest(KEY, expected_text.encode(), "sha256")).decode()
        self.assertEqual(q["sig"], [expected])
        self.assertEqual(q["sr"], ["b"])
        self.assertEqual(q["sp"], ["rcw"])

    def test_sas_scope(self):
        sas = fixture_sas("rcw")
        self.assertEqual(br.parse_token("?" + sas, "upload", "c"), sas)
        read_container = fixture_sas("r")
        read_blob = fixture_sas("r", "b")
        self.assertEqual(br.parse_token(read_container, "read", "c"), read_container)
        self.assertEqual(br.parse_token(read_blob, "read", "b"), read_blob)
        br.parse_token(fixture_sas("rcw", "", ss="b", srt="o"), "upload", "c")
        for bad in (fixture_sas("rcw", "b"), fixture_sas("r"), "https://fake.blob.core.windows.net/?sig=test",
                    fixture_sas("rcw", se="2000-01-01T00:00:00Z")):
            with self.assertRaises(br.BlobError):
                br.parse_token(bad, "upload", "c")
        with self.assertRaises(br.BlobError):
            br.parse_token(sas, "read", "c")
        with self.assertRaises(br.BlobError):
            br.parse_token(fixture_sas("r", "", ss="b", srt="o"), "read", "c")

    def test_head_status(self):
        opener = Mock()
        response = Mock()
        response.__enter__ = Mock(return_value=response)
        response.__exit__ = Mock(return_value=False)
        response.status = 200
        response.headers = {"x-ms-meta-sha256": "a" * 64, "Content-Length": "42"}
        opener.open.return_value = response
        with patch.object(br, "build_opener", return_value=opener):
            self.assertEqual(br.metadata("https://example.invalid/blob?sig=fixture"), ("a" * 64, 42))
            req = opener.open.call_args.args[0]
            self.assertEqual(req.get_method(), "HEAD")
            for code, header, absent in ((404, "BlobNotFound", True), (404, "ContainerNotFound", False),
                                         (403, "AuthenticationFailed", False), (301, "", False)):
                opener.open.side_effect = HTTPError("https://example.invalid/?sig=do-not-print", code,
                                                    "", {"x-ms-error-code": header}, io.BytesIO())
                if absent:
                    self.assertIsNone(br.metadata("https://example.invalid/blob"))
                else:
                    with self.assertRaises(br.BlobError) as error:
                        br.metadata("https://example.invalid/blob")
                    self.assertNotIn("do-not-print", str(error.exception))

    def test_upload_and_sas_modes(self):
        with tempfile.TemporaryDirectory() as stage:
            java, spark = Path(stage) / "java.tar.gz", Path(stage) / "spark.tar.gz"
            java.write_bytes(b"java fixture")
            spark.write_bytes(b"spark fixture")
            expected = [br.sha_and_size(java), br.sha_and_size(spark)]
            for mode, env in (("key", {"AZURE_STORAGE_KEY": base64.b64encode(KEY).decode()}),
                              ("sas", {"AZURE_STORAGE_SAS_TOKEN": fixture_sas("rcw")})):
                with patch.dict(os.environ, env, clear=True):
                    c = br.RuntimeBlobs("fakeaccount", "china", "runtime", 2, mode, "upload")
                    with patch.object(br, "metadata", side_effect=[expected[0], None, *expected]), \
                         patch.object(br, "azcopy_upload") as azcopy, contextlib.redirect_stdout(io.StringIO()) as output:
                        c.upload_pair(stage, BLOBS)
                        azcopy.assert_called_once()
                        file, url, digest, token = azcopy.call_args.args
                        self.assertEqual(file, spark)
                        self.assertTrue(url.startswith("https://fakeaccount.blob.core.chinacloudapi.cn/runtime/"))
                        self.assertEqual(digest, expected[1][0])
                        self.assertEqual(parse_qs(token)["sp"], ["rcw"])
                        self.assertIn(expected[0][0], output.getvalue())
                        self.assertIn(expected[1][0], output.getvalue())
                    # Existing conflict in second blob must stop before the first upload.
                    with patch.object(br, "metadata", side_effect=[None, ("f" * 64, 1)]), \
                         patch.object(br, "azcopy_upload") as azcopy:
                        with self.assertRaises(br.BlobError):
                            c.upload_pair(stage, BLOBS)
                        azcopy.assert_not_called()
            # Read exports refuse upload credentials and only permit read scope.
            with patch.dict(os.environ, {"AZURE_STORAGE_SAS_TOKEN": fixture_sas("rcw")}, clear=True):
                with self.assertRaises(br.BlobError):
                    br.RuntimeBlobs("fakeaccount", "china", "runtime", 2, "sas", "sas")
            for mode, env in (("key", {"AZURE_STORAGE_KEY": base64.b64encode(KEY).decode()}),
                              ("sas", {"AZURE_STORAGE_READ_SAS_TOKEN": fixture_sas("r")}),
                              ("sas", {"AZURE_JAVA_READ_SAS_TOKEN": fixture_sas("r", "b"),
                                       "AZURE_SPARK_READ_SAS_TOKEN": fixture_sas("r", "b")})):
                with patch.dict(os.environ, env, clear=True), patch.object(br, "metadata", side_effect=expected), \
                     contextlib.redirect_stdout(io.StringIO()) as output:
                    c = br.RuntimeBlobs("fakeaccount", "public", "runtime", 2, mode, "sas")
                    c.read_urls(BLOBS)
                    self.assertEqual(len(output.getvalue().splitlines()), 2)
                    self.assertIn("blob.core.windows.net", output.getvalue())
                    self.assertIn("sp=r", output.getvalue())
                    self.assertNotIn("sp=rcw", output.getvalue())

    def test_azcopy_subprocess_no_account_key(self):
        proc = Mock()
        proc.__enter__ = Mock(return_value=proc)
        proc.__exit__ = Mock(return_value=False)
        proc.stdout = ["sensitive sig=secret&sv=1\n"]
        proc.wait.return_value = 0
        with patch.dict(os.environ, {k: "secret" for k in br.SECRET_ENV}, clear=True), \
             patch.object(br.subprocess, "Popen", return_value=proc) as popen, \
             contextlib.redirect_stderr(io.StringIO()) as stderr:
            br.azcopy_upload(Path("file"), "https://example.invalid/?sig=secret", "a" * 64, "sig=secret")
            args = popen.call_args.args[0]
            self.assertIn("--overwrite=false", args)
            self.assertIn("--from-to=LocalBlob", args)
            self.assertFalse(set(br.SECRET_ENV) & set(popen.call_args.kwargs["env"]))
            self.assertNotIn("secret", stderr.getvalue())


if __name__ == "__main__":
    unittest.main()
