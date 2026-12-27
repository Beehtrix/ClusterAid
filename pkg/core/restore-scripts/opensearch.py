# Restores a snapshot into an empty OpenSearch, in the image of the snapshot job and with its
# login. RESTORE_BUCKET is the bucket, RESTORE_REPOSITORY what the snapshot job calls it, and
# RESTORE_KEY the snapshot's name.
import base64
import json
import os
import pathlib
import ssl
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

import yaml

# OpenSearch fills these itself. An index with a dot in front holds its own settings.
OWN_INDICES = (".", "security-auditlog-", "top_queries-")


def stop(code, why):
    why = why[:500]
    print(why, file=sys.stderr)
    try:
        pathlib.Path("/dev/termination-log").write_text(why)
    except OSError:
        pass
    sys.exit(code)


settings = yaml.safe_load(pathlib.Path("/etc/curator/configs/config.yml").read_text()).get("client") or {}
hosts = settings.get("hosts") or "127.0.0.1"
host = hosts[0] if isinstance(hosts, list) else hosts
if "://" not in host:
    host = ("https://" if settings.get("use_ssl") else "http://") + host
address = urllib.parse.urlsplit(host)
port = address.port or settings.get("port") or 9200
base = f"{address.scheme}://{address.hostname}:{port}/{(settings.get('url_prefix') or '').strip('/')}".rstrip("/")
login = settings.get("http_auth")
if settings.get("username"):
    login = f"{settings['username']}:{settings['password']}"
if not login and address.username:
    login = f"{urllib.parse.unquote(address.username)}:{urllib.parse.unquote(address.password or '')}"
tls = ssl.create_default_context(cafile=settings.get("certificate") or None)
if settings.get("ssl_no_validate"):
    tls.check_hostname, tls.verify_mode = False, ssl.CERT_NONE


def call(method, path, body=None):
    request = urllib.request.Request(base + path, method=method, data=json.dumps(body).encode() if body is not None else None)
    request.add_header("Content-Type", "application/json")
    if login:
        request.add_header("Authorization", "Basic " + base64.b64encode(str(login).encode()).decode())
    try:
        with urllib.request.urlopen(request, context=tls if base.startswith("https") else None) as response:
            return response.status, json.load(response)
    except urllib.error.HTTPError as error:
        try:
            reason = json.load(error)["error"]
            causes = reason.get("root_cause") if isinstance(reason, dict) else None
            return error.code, causes[0]["reason"] if causes else str(reason)
        except (ValueError, KeyError, IndexError):
            return error.code, error.reason


deadline = time.time() + 600
while True:
    try:
        status, answer = call("GET", "/_cluster/health?wait_for_status=yellow&timeout=10s")
        if status == 200 and not answer["timed_out"]:
            break
    except (OSError, ValueError) as error:
        answer = error
    if time.time() > deadline:
        stop(1, f"couldn't reach OpenSearch: {answer}")
    time.sleep(10)

status, found = call("GET", "/_cat/indices?format=json&expand_wildcards=all&h=index,docs.count")
if status != 200:
    stop(1, f"couldn't list the indices: {found}")
there = {index["index"]: int(index["docs.count"] or 0) for index in found}
used = [name for name, documents in there.items() if documents and not name.startswith(OWN_INDICES)]
if used:
    stop(3, f"OpenSearch already has data, such as the index {used[0]}, so nothing was restored")

# The snapshot job needs this too, and a new cluster doesn't have it.
repository = "/_snapshot/" + urllib.parse.quote(os.environ["RESTORE_REPOSITORY"], safe="")
status, answer = call("GET", repository)
if status == 404:
    status, answer = call("PUT", repository, {"type": "s3", "settings": {"bucket": os.environ["RESTORE_BUCKET"]}})
if status != 200:
    stop(1, f"OpenSearch can't use the snapshot bucket: {answer}")

snapshot = repository + "/" + urllib.parse.quote(os.environ["RESTORE_KEY"], safe="")
status, answer = call("GET", snapshot)
if status != 200:
    stop(1, f"couldn't read the snapshot: {answer}")
state, indices = answer["snapshots"][0]["state"], answer["snapshots"][0]["indices"]
if state != "SUCCESS":
    stop(1, f"the snapshot isn't complete, OpenSearch calls it {state}: nothing was restored")

# OpenSearch lets no login restore its own indices. The dashboards are in .kibana.
wanted = [name for name in indices if name.startswith(".kibana") or not name.startswith(".")]
wanted = [name for name in wanted if not (name in there and name.startswith(OWN_INDICES))]
clash = [name for name in wanted if name in there]
if clash:
    stop(1, f"OpenSearch already has an empty index {clash[0]}, so nothing was restored: delete it first")
if not wanted:
    stop(1, "the snapshot holds no index to restore")
status, answer = call("POST", snapshot + "/_restore?wait_for_completion=true", {"indices": ",".join(wanted), "include_global_state": False})
if status != 200:
    stop(1, f"restoring the snapshot failed: {answer}")
shards = answer["snapshot"]["shards"]
if shards["failed"]:
    stop(1, f"{shards['failed']} of {shards['total']} shards weren't restored, so some indices are missing data")
print(f"Restored {len(wanted)} indices from {os.environ['RESTORE_KEY']}")
