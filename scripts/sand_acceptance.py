"""Exercise both Sand video contracts through a gateway binary, MySQL 5.7 and Redis.

Install volcengine-python-sdk[ark] and requests. Run with BINARY OUTPUT_DIRECTORY.
Only loopback mock upstreams receive requests. Docker supplies isolated databases.
"""
import hashlib
import json
import secrets
import sys
import threading
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import unquote

from volcenginesdkarkruntime import Ark

sys.path.insert(0, str(Path(__file__).resolve().parent / "billing_exact"))
from run import Suite, local_services, serve

ARK = "/compatible/ark/api/v3/contents/generations/tasks"
NATIVE = "/v2/generations"
XL = "sand-xinglang-v1"
OFFICIAL = "sandai-official-magi-2"


class Provider(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def reply(self, status, data, kind="application/json", location=None):
        raw = data if isinstance(data, bytes) else json.dumps(data).encode()
        self.send_response(status)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(raw)))
        if location:
            self.send_header("Location", location)
        self.end_headers()
        self.wfile.write(raw)

    def do_POST(self):
        server = self.server
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        server.log.append(("POST", self.path, body))
        assert self.headers["Authorization"] == "Bearer " + server.key
        if server.block:
            server.block = False
            server.received.set()
            assert server.release.wait(20)
        receipt = server.ids.pop(0)
        server.known.add(receipt)
        native_official = server.official and not self.path.endswith("/tasks")
        self.reply(202 if native_official else 200, {"id": receipt},
                   location=self.path + "/" + receipt if native_official else None)

    def do_GET(self):
        server = self.server
        server.log.append(("GET", self.path))
        if self.path.startswith("/movie/"):
            assert "Authorization" not in self.headers
            self.reply(200, unquote(self.path).encode(), "video/mp4")
            return
        receipt = unquote(self.path.rsplit("/", 1)[1])
        if self.headers.get("Authorization") != "Bearer " + server.key or receipt not in server.known:
            self.reply(404, {"code": "generation_not_found"})
            return
        link = f"http://127.0.0.1:{server.server_port}/movie/{receipt}"
        obj = dict(id=receipt, model="magi-2", status="succeeded", usage={"seconds": 5})
        if "/contents/generations/tasks/" in self.path:
            obj["content"] = {"video_url": link}
        else:
            obj["output"] = {"videoUrl": link}
        self.reply(200, obj)


def main(binary, output):
    output.mkdir(parents=True, exist_ok=True)
    (output / "private").mkdir(exist_ok=True, mode=0o700)
    with ExitStack() as stack:
        services = stack.enter_context(local_services(output))
        suite = Suite(binary.resolve(), output, services, lambda: None)
        version = services.db("SELECT VERSION() AS version")[0]["version"]
        assert version.startswith("5.7.")
        providers = []
        for name, receipts in (("a", ["task_AbC123"]), ("b", ["task_New", "task_AbC123", "task_Third", "task_native", "task_ark"]),
                               ("official", ["987654321", "987654322", "987654323", "ark-Official"])):
            server = ThreadingHTTPServer(("127.0.0.1", 0), Provider)
            server.official = name == "official"
            server.key = "official-key" if server.official else "xinglang-key"
            server.log, server.ids, server.known = [], receipts, set()
            server.block = name == "a"
            server.received, server.release = threading.Event(), threading.Event()
            providers.append(stack.enter_context(serve(server)))
        a, b, official = providers
        stack.callback(suite.stop_app)
        suite.start_app()
        password = secrets.token_urlsafe(12)
        suite.api("/api/setup", "POST", body=dict(username="sandroot", password=password,
                  confirmPassword=password, SelfUseModeEnabled=True, DemoSiteEnabled=False))
        def login(name):
            return suite.api("/api/user/login", "POST", body=dict(username=name, password=password))["access_token"]
        suite.admin = login("sandroot")
        suite.api("/api/user/", "POST", suite.admin, dict(username="sanduser", password=password, role=1))
        user = login("sanduser")
        uid = suite.api("/api/user/self", auth=user)["id"]
        suite.api("/api/user/manage", "POST", suite.admin, dict(id=uid, action="add_quota", mode="add", value=50000000))
        token = suite.api("/api/token/", "POST", user, dict(name="sand", expired_time=-1, remain_quota=40000000, group="default"))
        key = token.get("key") or services.db("SELECT `key` FROM tokens WHERE id=?", [token["id"]])[0]["key"]
        for name, value in {"RetryTimes": "0", "LogConsumeEnabled": "true", "GroupRatio": {"default": 1},
                            "billing_setting.billing_mode": {"magi-2": "tiered_expr"},
                            "billing_setting.billing_expr": {"magi-2": 'tier("seconds", float(param("duration") ?? 5) * 100000)'}}.items():
            suite.option(name, value)

        def channel(server, profile, prefix="", paths=None, ark=False, id=None):
            config = {"profile_id": profile, "sand": {"paths": paths or {}, "ark_enabled": ark,
                      "account_id": "sand-org" if profile == OFFICIAL else "xl-org"}}
            ch = dict(name=profile, type=999, models="magi-2", group="default", base_url=f"http://127.0.0.1:{server.server_port}{prefix}",
                      setting=json.dumps({"protocol": config}), weight=1, auto_ban=0)
            if id:
                suite.api("/api/channel/", "PUT", suite.admin, {**ch, "id": id})
                return id
            suite.api("/api/channel/", "POST", suite.admin, {"mode": "single", "channel": {**ch, "key": server.key}})
            return services.db("SELECT id FROM channels WHERE name=?", [profile])[0]["id"]

        def call(path, method="GET", body=None, status=200):
            response = suite.request(path, method, key, body)
            assert response.status_code == status, (method, path, response.status_code, response.text[:600])
            return response

        def post(path="/v1/videos", data=None, status=200):
            response = call(path, "POST", {"model": "magi-2", **(data or {"prompt": "scene", "seed": 0, "generate_audio": False})}, status)
            obj = response.json()
            return obj.get("id") or obj["data"]["task_id"]

        def balance():
            return [services.db("SELECT quota FROM users WHERE id=?", [uid])[0]["quota"],
                    services.db("SELECT remain_quota FROM tokens WHERE id=?", [token["id"]])[0]["remain_quota"]]

        ch = channel(a, XL, "/old")
        suite.stop_app()
        suite.start_app()
        initial = balance()
        with ThreadPoolExecutor(1) as pool:
            pending = pool.submit(post)
            assert a.received.wait(10)
            try:
                paths = {"native_create": "/make", "native_query": "/lookup/{id}"}
                channel(b, XL, "/new", paths, id=ch)
            finally:
                a.release.set()
            old_id = pending.result()
        assert a.log == [("POST", "/old/v2/generations", {"model":"magi-2", "parts":[{"type":"text","text":"scene"}],
                         "duration":5, "aspectRatio":"16:9", "seed":0, "generateAudio":False})], a.log
        suite.stop_app()
        suite.start_app()
        call("/v1/videos/" + old_id)
        call("/v1/videos/" + old_id + "/content", status=403)
        assert ("GET", "/old/v2/generations/task_AbC123") in a.log and not b.log
        # A loopback CDN is intentionally blocked by the production downloader.
        # The route test uses a CDN test transport to check signed bytes and keys.
        other = post("/v1/video/generations")
        call("/v1/video/generations/" + other)
        assert ("GET", "/new/lookup/task_New") in b.log
        duplicate = post()
        assert duplicate == old_id
        assert [u-v for u,v in zip(initial,balance())] == [500000,500000]
        paths["native_query"] = "/only-query/{id}"
        channel(b, XL, "/new", paths, id=ch)
        third = post()
        call("/v1/videos/" + third)
        call("/v1/videos/" + other)
        assert ("GET", "/new/only-query/task_Third") in b.log and b.log[-1][1]=="/new/lookup/task_New"
        result = suite.request(f"/api/channel/{ch}/sand/migrate-read","POST",suite.admin,dict(kind="video",id=old_id))
        assert result.json()["success"], result.text
        count = len(a.log)
        call("/v1/videos/" + old_id)
        assert len(a.log)==count and b.log[-1][1]=="/new/only-query/task_AbC123"
        assert sum(x[0]=="POST" for x in a.log)==1
        assert sum(x[0]=="POST" for x in b.log)==3
        assert all("ark" not in entry[1] for p in (a,b) for entry in p.log)
        native = post(NATIVE, {"parts":[{"type":"text","text":"scene"}]})
        assert call(NATIVE+"/"+native).json()["output"]["videoUrl"]
        channel(b, XL, "/new", paths, ark=True, id=ch)

        def sdk():
            with Ark(api_key=key,base_url=suite.base+"/compatible/ark/api/v3",max_retries=0) as client:
                job=client.content_generation.tasks.create(model="magi-2",content=[{"type":"text","text":"scene"}],
                                                          duration=5,ratio="16:9")
                result=client.content_generation.tasks.get(task_id=job.id)
                assert result.id==job.id and result.content.video_url
        sdk()
        off = channel(official,OFFICIAL,ark=True)
        # Both channels provide the same model. Select the official channel by priority.
        suite.api("/api/channel/","PUT",suite.admin,{"id":off,"priority":100})
        native = post(NATIVE, {"duration":5,"aspectRatio":"16:9","parts":[{"type":"text","text":"scene"}]}, 202)
        assert native.isdigit() and call(NATIVE+"/"+native).json()["output"]["videoUrl"]
        for path in ("/v1/videos","/v1/video/generations"):
            public = post(path)
            call(path+"/"+public)
            call("/v1/videos/"+public+"/content", status=403)
        sdk()
        final = balance()
        assert [u-v for u,v in zip(initial,final)] == [9*250000,9*250000], (initial,final)
        tasks = services.db("SELECT task_id,quota,status,channel_id FROM tasks ORDER BY id")
        logs = services.db("SELECT request_id, token_id, type, quota, "
                           "JSON_UNQUOTE(JSON_EXTRACT(other,'$.task_id')) AS task_id "
                           "FROM logs WHERE user_id=? AND type IN (2,6) ORDER BY id", [uid])
        net = {task["task_id"]: 0 for task in tasks}
        for entry in logs:
            assert int(entry["token_id"]) == int(token["id"]), entry
            amount = int(entry["quota"])
            if amount:
                net[entry["task_id"]] += amount if int(entry["type"]) == 2 else -amount
        assert len(net) == 9 and all(v == 250000 for v in net.values()), net
        assert all(task["status"] == "SUCCESS" and int(task["quota"]) == 250000 for task in tasks)
        evidence = {"mysql": version, "binary":str(binary), "gateway_starts":suite.starts, "wallet_and_token_before":initial,
                    "wallet_and_token_after":final,"cost_per_video":250000,"unique_tasks":9,
                    "sha256":hashlib.sha256(binary.read_bytes()).hexdigest(),
                    "tasks":tasks, "billing_logs":logs, "net_by_public_id":net,
                    "providers":{"a":a.log,"b":b.log,"official":official.log}}
        (output/"video-evidence.json").write_text(json.dumps(evidence, indent=2,ensure_ascii=False))
        print(json.dumps({k:evidence[k] for k in ("mysql","gateway_starts","unique_tasks","wallet_and_token_before","wallet_and_token_after")}))
if __name__ == "__main__":
    main(Path(sys.argv[1]),Path(sys.argv[2]))
