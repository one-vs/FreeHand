# Regenerates the auth.json fixtures: uv run --project A:/DEV/freehend/FreeHand python gen.py <outdir>
import sys, time, shutil, pathlib
from freehand.runtime import auth
T = 1765000000.25
real_gmtime = time.gmtime
time.time = lambda: T
time.gmtime = lambda *a: real_gmtime(T)
out = pathlib.Path(sys.argv[1]); tmp = out / "_work"
shutil.rmtree(tmp, ignore_errors=True)
st = auth.Store(tmp)
def lf(p):  # the files are compared with LF line endings on every OS
    return p.read_bytes().replace(b"\r\n", b"\n")
def snap(name):
    (out / name).write_bytes(lf(st.path))
# login (first sign-in): same mutations as auth.login after the token exchange
data = st.load()
acct = data["accounts"].get("user-1") or {}
acct.update(subject="user-1", email="j\u00f6rg@example.com", issuer="http://issuer", client_id="app_issued",
            ext_agent_host_id="urn:uuid:00000000-0000-4000-8000-000000000000")
auth._apply_token_response(acct, {"access_token": "at1", "refresh_token": "rt1", "id_token": "idt1",
                                  "expires_in": 3600, "scope": "openid " + auth.PLAN_SCOPE})
data["accounts"]["user-1"] = acct; data["active"] = "user-1"; st.save(data); snap("login.json")
# refresh: no scope, no id_token, no token_type in the response
data = st.load(); acct = data["accounts"][data["active"]]
auth._apply_token_response(acct, {"access_token": "at2", "refresh_token": "rt2", "expires_in": 7200})
st.save(data); snap("refresh.json")
st.set_api_key("OPENAI_API_KEY", "sk-test"); snap("apikey.json")
st.set_api_key("ANTHROPIC_API_KEY", "sk-ant"); st.set_api_key("OPENAI_API_KEY", None); snap("apikey_removed.json")
data = st.load(); auth._clear_tokens(data["accounts"][data["active"]]); st.save(data); snap("logout.json")
shutil.rmtree(tmp)
st2 = auth.Store(tmp); st2.set_api_key("OPENAI_API_KEY", "sk-test"); (out / "apikey_fresh.json").write_bytes(lf(st2.path))
shutil.rmtree(tmp)
