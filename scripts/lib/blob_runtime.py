#!/usr/bin/env python3
"""Blob runtime authentication and verification; AzCopy performs all uploads."""
import argparse
import base64
import binascii
import hashlib
import hmac
import os
import re
import shlex
import subprocess
import sys
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.parse import parse_qsl, quote, urlencode
from urllib.request import Request, build_opener, HTTPRedirectHandler

VERSION = "2020-12-06"
SECRET_ENV = (
    "AZURE_STORAGE_KEY", "AZURE_STORAGE_SAS_TOKEN", "AZURE_STORAGE_READ_SAS_TOKEN",
    "AZURE_JAVA_READ_SAS_TOKEN", "AZURE_SPARK_READ_SAS_TOKEN",
    "AZURE_STORAGE_CONNECTION_STRING",
)


class BlobError(Exception):
    """An intentionally safe error message without URLs containing secrets."""


def log(message):
    print(f"[runtime] {message}", file=sys.stderr)


def sas_for_blob(key, account, container, blob, permissions, expires):
    """Construct a service SAS, per Azure Storage's 2020-12-06 format."""
    if permissions not in ("r", "rcw"):
        raise BlobError("Unsupported service SAS permissions")
    se = expires.astimezone(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    canonical = f"/blob/{account}/{container}/{blob}"
    fields = [
        permissions, "", se, canonical, "", "", "https", VERSION, "b",
        "", "", "", "", "", "", "",
    ]
    signature = base64.b64encode(hmac.new(
        key, "\n".join(fields).encode("utf-8"), hashlib.sha256
    ).digest()).decode("ascii")
    return urlencode({"sv": VERSION, "spr": "https", "se": se,
                      "sr": "b", "sp": permissions, "sig": signature})


def parse_token(raw, purpose, scope):
    """Check caller-provided SAS metadata without attempting to re-sign it."""
    token = raw.strip()
    if token.startswith("?"):
        token = token[1:]
    if not token or any(c.isspace() for c in token) or "#" in token or "://" in token:
        raise BlobError("Expected a SAS query token, not a full URL")
    try:
        pairs = parse_qsl(token, keep_blank_values=True, strict_parsing=True)
        q = dict(pairs)
        if len(q) != len(pairs) or not q.get("sig") or not q.get("sv"):
            raise ValueError
        expiry = datetime.fromisoformat(q["se"].replace("Z", "+00:00"))
        if expiry.tzinfo is None or expiry <= datetime.now(timezone.utc):
            raise BlobError("SAS has expired or has no timezone")
        if q.get("st"):
            start = datetime.fromisoformat(q["st"].replace("Z", "+00:00"))
            if start.tzinfo is None or start > datetime.now(timezone.utc):
                raise BlobError("SAS is not valid yet; check its start time and your clock")
        if not q.get("sp"):
            raise ValueError
    except (ValueError, KeyError):
        raise BlobError("SAS must include an explicit permission, expiry and signature") from None
    if q.get("spr") and "https" not in q["spr"].split(","):
        raise BlobError("SAS does not permit HTTPS")
    if purpose == "upload":
        if not {"r", "w"}.issubset(q["sp"]):
            raise BlobError("Upload SAS needs read and write permissions (recommend rcw)")
        # One token must be valid for both target blobs.
        if q.get("sr") != "c" and not ("b" in q.get("ss", "") and "o" in q.get("srt", "")):
            raise BlobError("Upload needs a container SAS or an account SAS permitting Blob objects")
    else:
        if q["sp"] != "r" or q.get("sr") != scope or "ss" in q:
            raise BlobError(f"Guest download requires a separate read-only {'blob' if scope == 'b' else 'container'} SAS (sp=r)")
    return token


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        # Do not send a SAS to a redirected host.
        return None


def metadata(url):
    """Use a read-authorized HEAD, treating only confirmed BlobNotFound as absent."""
    request = Request(url, method="HEAD", headers={"x-ms-version": VERSION})
    opener = build_opener(NoRedirect())
    for attempt in range(3):
        try:
            with opener.open(request, timeout=30) as response:
                if response.status != 200:
                    raise BlobError("Unexpected Blob Properties response")
                digest = response.headers.get("x-ms-meta-sha256", "")
                length = response.headers.get("Content-Length", "")
                if not re.fullmatch(r"[0-9a-fA-F]{64}", digest) or not length.isdecimal():
                    raise BlobError("Existing blob lacks valid SHA256 metadata or length")
                return (digest.lower(), int(length))
        except HTTPError as exc:
            code = exc.headers.get("x-ms-error-code", "") if exc.headers else ""
            exc.close()
            if exc.code == 404 and code == "BlobNotFound":
                return None
            if exc.code in (429, 500, 502, 503, 504) and attempt < 2:
                time.sleep(attempt + 1)
                continue
            safe_code = code if re.fullmatch(r"[A-Za-z0-9_]{1,80}", code) else "Unknown"
            raise BlobError(f"Blob Properties failed: HTTP {exc.code} ({safe_code})") from None
        except (URLError, TimeoutError, OSError):
            if attempt < 2:
                time.sleep(attempt + 1)
                continue
            raise BlobError("Blob Properties connection failed; check storage endpoint, DNS, proxy and TLS") from None


def sha_and_size(path):
    if not path.is_file() or path.is_symlink():
        raise BlobError("Missing or unsafe runtime archive")
    digest = hashlib.sha256()
    count = 0
    with path.open("rb") as stream:
        for chunk in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(chunk)
            count += len(chunk)
    if not count:
        raise BlobError("Runtime archive is empty")
    return digest.hexdigest(), count


def azcopy_upload(file, url, digest, token):
    env = {k: v for k, v in os.environ.items() if k not in SECRET_ENV}
    args = ["azcopy", "copy", str(file), url, "--from-to=LocalBlob",
            "--overwrite=false", "--metadata", f"sha256={digest}", "--put-md5"]
    # AzCopy gets only its SAS URL, not the account key or any other token.
    # Redact the signature and exact token from terminal output.
    try:
        with subprocess.Popen(args, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                              text=True, errors="replace") as proc:
            for line in proc.stdout:
                line = line.replace(token, "<redacted SAS>")
                line = re.sub(r"(?i)(sig=)[^&\s\"'<>]+", r"\1<redacted>", line)
                print(line, end="", file=sys.stderr, flush=True)
            if proc.wait():
                raise BlobError("AzCopy upload failed")
    except OSError:
        raise BlobError("Cannot execute AzCopy v10") from None


class RuntimeBlobs:
    def __init__(self, account, cloud, container, ttl, mode, operation):
        if not re.fullmatch(r"[a-z0-9]{3,24}", account):
            raise BlobError("Invalid storage account")
        if not re.fullmatch(r"[a-z0-9][a-z0-9-]{1,61}[a-z0-9]", container) or "--" in container:
            raise BlobError("Invalid container")
        suffixes = {"china": "blob.core.chinacloudapi.cn", "public": "blob.core.windows.net"}
        if cloud not in suffixes or not 1 <= ttl <= 24:
            raise BlobError("Invalid Azure cloud or SAS lifetime")
        self.account = account
        self.container = container
        self.base = f"https://{account}.{suffixes[cloud]}/{container}"
        self.ttl = ttl
        self.mode = mode
        self.operation = operation
        if mode == "key":
            try:
                self.key = base64.b64decode(os.environ.get("AZURE_STORAGE_KEY", ""), validate=True)
                if len(self.key) != 64:
                    raise ValueError
            except (binascii.Error, ValueError):
                raise BlobError("AZURE_STORAGE_KEY must be a valid base64 Azure storage account key") from None
        elif mode == "sas":
            if operation == "upload":
                self.upload_sas = parse_token(os.environ.get("AZURE_STORAGE_SAS_TOKEN", ""), "upload", "c")
            elif os.environ.get("AZURE_JAVA_READ_SAS_TOKEN") or os.environ.get("AZURE_SPARK_READ_SAS_TOKEN"):
                self.read_sas = [
                    parse_token(os.environ.get("AZURE_JAVA_READ_SAS_TOKEN", ""), "read", "b"),
                    parse_token(os.environ.get("AZURE_SPARK_READ_SAS_TOKEN", ""), "read", "b"),
                ]
            else:
                raw = os.environ.get("AZURE_STORAGE_READ_SAS_TOKEN") or os.environ.get("AZURE_STORAGE_SAS_TOKEN", "")
                read_sas = parse_token(raw, "read", "c")
                self.read_sas = [read_sas, read_sas]
        else:
            raise BlobError("AUTH_MODE must be key or sas")

    def token(self, blob, permissions, index):
        if self.mode == "key":
            return sas_for_blob(self.key, self.account, self.container, blob, permissions,
                                datetime.now(timezone.utc) + timedelta(hours=self.ttl))
        if self.operation == "upload":
            return self.upload_sas
        return self.read_sas[index]

    def url(self, blob, token):
        return f"{self.base}/{quote(blob, safe='/')}?{token}"

    def properties(self, blob, index):
        return metadata(self.url(blob, self.token(blob, "r", index)))

    def upload_pair(self, stage, blobs):
        files = [Path(stage) / "java.tar.gz", Path(stage) / "spark.tar.gz"]
        expected = [sha_and_size(f) for f in files]
        # Check both existing destinations before writing either one.
        present = [self.properties(blob, i) for i, blob in enumerate(blobs)]
        for blob, actual, want in zip(blobs, present, expected):
            if actual is not None and actual != want:
                raise BlobError(f"Existing blob differs: {blob}; choose a new revision, never overwrite")
        for i, (file, blob, actual, want) in enumerate(zip(files, blobs, present, expected)):
            if actual is None:
                log(f"Uploading: {blob}")
                token = self.token(blob, "rcw", i)
                azcopy_upload(file, self.url(blob, token), want[0], token)
            else:
                log(f"Already exists; skipping: {blob}")
        # Reconfirm the complete pair before returning any deployment hashes.
        for i, (blob, want) in enumerate(zip(blobs, expected)):
            if self.properties(blob, i) != want:
                raise BlobError(f"Remote SHA256 metadata or length differs: {blob}")
            log(f"Ready: {self.base}/{blob}")
        print(f'spark:\n  java_sha256: "{expected[0][0]}"\n  spark_sha256: "{expected[1][0]}"')

    def read_urls(self, blobs):
        urls, digests = [], []
        for i, blob in enumerate(blobs):
            actual = self.properties(blob, i)
            if actual is None:
                raise BlobError(f"Missing runtime blob: {blob}")
            urls.append(self.url(blob, self.token(blob, "r", i)))
            digests.append(actual[0])
        for name, url in zip(("AES_JAVA_BLOB_URL", "AES_SPARK_BLOB_URL"), urls):
            print(f"export {name}={shlex.quote(url)}")
        log(f"java_sha256={digests[0]}")
        log(f"spark_sha256={digests[1]}")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("operation", choices=("upload", "sas"))
    parser.add_argument("account")
    parser.add_argument("cloud", choices=("china", "public"))
    parser.add_argument("container")
    parser.add_argument("ttl", type=int)
    parser.add_argument("auth_mode", choices=("key", "sas"))
    parser.add_argument("stage")
    parser.add_argument("java_blob")
    parser.add_argument("spark_blob")
    args = parser.parse_args()
    try:
        client = RuntimeBlobs(args.account, args.cloud, args.container, args.ttl,
                              args.auth_mode, args.operation)
        blobs = (args.java_blob, args.spark_blob)
        if args.operation == "upload":
            client.upload_pair(args.stage, blobs)
        else:
            client.read_urls(blobs)
    except BlobError as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 1
    except OSError:
        print("ERROR: Local runtime file or connection error", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
