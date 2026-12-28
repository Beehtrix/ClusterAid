# Loads a dump of ghcr.io/obmondo/mongodb-backup into an empty MongoDB, in that image.
# It uses the backup job's settings. RESTORE_KEY is the dump's place in the bucket, and
# RESTORE_URI_<n> are the logins of the database's own users.
import json
import os
import pathlib
import re
import subprocess
import sys
import tempfile
import time

import pymongo
from pymongo.errors import PyMongoError

# MongoDB's own. The operator makes the users again, with the passwords of the new cluster.
OWN_DATABASES = {"admin", "config", "local"}
NEEDED = {"find", "insert", "createCollection", "createIndex"}


def without_logins(text):
    return re.sub(r"//[^/@\s]*@", "//", text)


def stop(code, why):
    why = without_logins(why)[:500]
    print(why, file=sys.stderr)
    try:
        pathlib.Path("/dev/termination-log").write_text(why)
    except OSError:
        pass
    sys.exit(code)


def run(command):
    done = subprocess.run(command, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    output = without_logins(done.stdout)
    print(output)
    lines = [line for line in output.splitlines() if re.search(r"error|fail|denied|unauthorized", line, re.I)]
    return done.returncode == 0, (lines or output.splitlines() or ["no output"])[-1]


def without_database(uri):
    """The same login for the whole server: a database in the address limits mongorestore to it."""
    address, database, options = re.fullmatch(r"(mongodb(?:\+srv)?://[^/?]*)/?([^?]*)\??(.*)", uri).groups()
    if database and not re.search(r"(^|&)authSource=", options, re.I):
        options = "&".join(filter(None, [options, "authSource=" + database]))
    return address + "/" + ("?" + options if options else "")


def may_write(client, database):
    info = client.admin.command("connectionStatus", showPrivileges=True)["authInfo"]
    if not info["authenticatedUsers"]:
        return True  # The server asks for no login.
    allowed = set()
    for privilege in info["authenticatedUserPrivileges"]:
        resource = privilege["resource"]
        everywhere = resource.get("anyResource") or resource.get("db") == ""
        if (everywhere or resource.get("db") == database) and not resource.get("collection"):
            allowed.update(privilege["actions"])
    return NEEDED <= allowed


def connect(uris):
    """The logins that work, as soon as the backup's own does or the time is up."""
    deadline = time.time() + 300
    while True:
        clients, problem = [], None
        for uri in uris:
            try:
                client = pymongo.MongoClient(uri, serverSelectionTimeoutMS=10000)
                client.admin.command("ping")
                clients.append((uri, client))
            except (PyMongoError, ValueError) as error:
                problem = problem or error
        if clients and (problem is None or time.time() > deadline):
            return clients
        if time.time() > deadline:
            stop(1, f"couldn't reach the database: {problem}")
        time.sleep(10)


work = pathlib.Path(tempfile.mkdtemp(dir="/backup"))
uris = [os.environ["MONGO_URI"]] + [os.environ[name] for name in sorted(os.environ) if name.startswith("RESTORE_URI_")]
clients = connect([without_database(uri) for uri in uris])

download = ["aws", "s3", "cp", "--only-show-errors", f"s3://{os.environ['S3_BUCKET']}/{os.environ['RESTORE_KEY']}", str(work / "dump.gz")]
if os.environ.get("AWS_S3_ENDPOINT"):
    download.append("--endpoint-url=" + os.environ["AWS_S3_ENDPOINT"])
for left in range(4, -1, -1):
    downloaded, problem = run(download)
    if downloaded:
        break
    if not left:
        stop(1, f"couldn't download the dump: {problem}")
    time.sleep(10)
unpacked, problem = run(["tar", "-xzf", str(work / "dump.gz"), "-C", str(work)])
if not unpacked:
    stop(1, f"the dump can't be unpacked, nothing was loaded: {problem}")
(work / "dump.gz").unlink()

dump = work / "backup" / "dump"
databases = sorted(d.name for d in dump.iterdir() if d.is_dir() and d.name not in OWN_DATABASES) if dump.is_dir() else []
if not databases:
    stop(1, "the dump holds no database, nothing was loaded")

# Every check comes before the first write.
logins = {}
for database in databases:
    for uri, client in clients:
        if may_write(client, database):
            logins[database] = uri
            break
    else:
        stop(1, f"no user in the database's settings may write to {database}, nothing was loaded: give one readWrite on it")
    for collection in client[database].list_collection_names():
        if not collection.startswith("system.") and client[database][collection].find_one() is not None:
            stop(3, f"the database {database} already has data, so nothing was loaded")

for database in databases:
    config = work / "login.yaml"
    config.write_text("uri: " + json.dumps(logins[database]) + "\n")
    config.chmod(0o600)
    command = ["mongorestore", f"--config={config}", f"--nsInclude={database}.*", "--stopOnError", "--numParallelCollections=1"]
    if any(dump.glob("*/*.bson.gz")):
        command.append("--gzip")
    loaded, problem = run(command + [str(dump)])
    if not loaded:
        stop(1, f"loading {database} failed, so it may hold a part of its data: {problem}")
print("Loaded " + os.environ["RESTORE_KEY"])
