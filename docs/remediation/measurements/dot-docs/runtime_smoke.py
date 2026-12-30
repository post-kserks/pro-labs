#!/usr/bin/env python3
"""Run the documented native CLI and API examples on isolated local instances."""
import contextlib, json, os, shutil, socket, subprocess, tempfile, time, urllib.error, urllib.request
from pathlib import Path
HERE=Path(__file__).resolve().parent
ROOT=HERE.parents[3]
ENV={k:v for k,v in os.environ.items() if not k.startswith("VAULTDB_")}
ENV.update(GOWORK="off",GOMAXPROCS="4",GOMEMLIMIT="3GiB",GOGC="100",VAULTDB_AUTH_ENABLED="false")
def cmd(args,cwd,env=None):
    r=subprocess.run(args,cwd=cwd,env=env or ENV,text=True,capture_output=True,timeout=90)
    print("+"," ".join(map(str,args)), "exit",r.returncode,flush=True)
    if r.stdout:print(r.stdout.strip(),flush=True)
    if r.returncode:raise RuntimeError(r.stderr)
    return r.stdout
def request(base,path,body=None):
    data=None if body is None else json.dumps(body).encode()
    req=urllib.request.Request(base+path,data=data,headers={"Content-Type":"application/json"} if data is not None else {})
    with urllib.request.urlopen(req,timeout=3) as r:return r.status,r.read().decode()
def query(base,q,db="demo",**kwargs):
    st,body=request(base,"/api/query",dict(query=q,database=db,**kwargs))
    data=json.loads(body);assert st==200 and data["status"]=="ok",data
    return data
@contextlib.contextmanager
def instance(root,bin,data,use_script=False):
    with contextlib.ExitStack() as stack:
        sockets=[stack.enter_context(socket.socket()) for _ in range(3)]
        for s in sockets:s.bind(("127.0.0.1",0))
        pg,hp,mp=[s.getsockname()[1] for s in sockets]
    monitor=f"http://127.0.0.1:{mp}"
    api=f"http://127.0.0.1:{hp}"
    if use_script:
        assert data==root/"data"
        (root/"build").mkdir();os.symlink(bin,root/"build/vaultdb-server")
        shutil.copy2(ROOT/"run.sh",root/"run.sh")
        args=["bash","run.sh","127.0.0.1",str(pg),str(hp),str(mp)]
    else:
        args=[str(bin),"-host","127.0.0.1","-port",str(pg),"-http-port",str(hp),"-monitor-port",str(mp),"-data",str(data)]
    path=root/"server.log"
    with path.open("w") as log:
        proc=subprocess.Popen(args,cwd=root,env=ENV,stdout=log,stderr=subprocess.STDOUT)
        try:
            for _ in range(150):
                if proc.poll() is not None:raise RuntimeError(f"server exited {proc.returncode}: {path.read_text()}")
                try:
                    if request(monitor,"/ready")[0]==200:break
                except (OSError,urllib.error.URLError):pass
                time.sleep(.025)
            else:raise RuntimeError("no readiness")
            yield api,monitor,pg,mp
        finally:
            proc.terminate();code=proc.wait(timeout=15);log.flush()
            assert code==0 and "shutdown complete" in path.read_text(),(code,path.read_text())
with tempfile.TemporaryDirectory(prefix="vaultdb-doc-smoke-") as raw:
    root=Path(raw); bins=root/"bins";bins.mkdir()
    for name in ("vaultdb-server","vaultdb-backup","vaultdb-encrypt","check-index"):
        cmd(["go","build","-trimpath","-o",str(bins/name),"./cmd/"+name],ROOT/"server")
    working=root/"run";working.mkdir()
    with instance(working,bins/"vaultdb-server",working/"data",True) as (api,monitor,pg,mp):
        cmd([str(bins/"vaultdb-server"),"-health-check","-monitor-port",str(mp)],working)
        query(api,"CREATE DATABASE demo;","")
        query(api,"CREATE TABLE users (id INT PRIMARY KEY, name TEXT NOT NULL, age INT);")
        result=query(api,"INSERT INTO users VALUES (1, 'Alice', 30), (2, 'Bob', 25);")
        print("actual insert result",json.dumps(result))
        result=query(api,"SELECT id,name,age FROM users WHERE age > $1 ORDER BY id;",params=["20"])
        assert result["rows"]==[[1,"Alice",30],[2,"Bob",25]],result
        print("quickstart JSON",json.dumps(result))
        code,sse=request(api,"/api/query/stream",{"database":"demo","query":"SELECT name FROM users ORDER BY id;"})
        assert code==200 and sse=='event: columns\ndata: ["name"]\n\nevent: row\ndata: ["Alice"]\n\nevent: row\ndata: ["Bob"]\n\nevent: done\ndata: {}\n\n',sse
        print("quickstart SSE PASS")
        session=query(api,"BEGIN;")["session_id"]
        query(api,"UPDATE users SET age=31 WHERE id=1;",session_id=session)
        query(api,"ROLLBACK;",session_id=session)
        assert query(api,"SELECT age FROM users WHERE id=1;")["rows"]==[[30]]
        print("transaction rollback PASS")
        code,html=request(api,"/dashboard");assert code==200 and "<html" in html.lower()
        print("inline HTTP dashboard response PASS (not browser interaction)")
        try:
            request(api,"/dashboard.js")
        except urllib.error.HTTPError as e:
            assert e.code==404
            print("KNOWN LIMITATION dashboard JavaScript route is missing (HTTP 404)")
        else: raise RuntimeError("dashboard.js now served: update documentation and test interactively")

        for source,cwd,name,envname,envval in (
            ("go_sdk_smoke.go.txt",ROOT/"client/go","sdk","DOC_HTTP",api),
            ("pgx_smoke.go.txt",ROOT/"server","pgx","DOC_PG",f"postgres://postgres@127.0.0.1:{pg}/demo?sslmode=disable")):
            dest=root/(name+".go");shutil.copy2(HERE/source,dest);cmd(["go","run",str(dest)],cwd,dict(ENV,**{envname:envval},DOC_PG_PORT=str(pg)))
        py="from vaultdb.client import Client; import sys\nc=Client('127.0.0.1',int(sys.argv[1]))\ntry:\n c.connect()\nexcept (OSError,ValueError,RuntimeError) as e:\n print('Legacy Python TCP rejected by PGWire:',type(e).__name__,e)\nelse:\n raise RuntimeError('unexpected legacy handshake success')\nfinally:\n c.close()"
        cmd(["python3","-B","-c",py,str(pg)],ROOT/"client/python")
        tsx=next((x for x in (Path.home()/".npm/_npx").glob("*/node_modules/.bin/tsx") if x.is_file()),None)
        if tsx:
            js="""import {Client} from './src/client.ts'; (async()=>{const c=new Client('127.0.0.1',Number(process.env.DOC_PG_PORT));let timer;try{ await Promise.race([c.connect(),new Promise((_,reject)=>{timer=setTimeout(()=>reject(new Error('handshake timeout')),2000)})]); throw new Error('unexpected legacy success'); }catch(e){if(String(e).includes('unexpected legacy success'))throw e;console.log('Legacy JS TCP rejected by PGWire:',String(e));}finally{clearTimeout(timer);await c.close()}})().catch(e=>{console.error(e);process.exitCode=1});"""
            r=subprocess.run([str(tsx),"-e",js],cwd=ROOT/"client/js",env=dict(ENV,DOC_PG_PORT=str(pg)),text=True,capture_output=True,timeout=10)
            print("Legacy JavaScript exit",r.returncode,r.stdout.strip(),r.stderr.strip())
            if r.returncode:
                assert "ECONNRESET" in r.stderr and "Unhandled" in r.stderr, r.stderr
                print("KNOWN LIMITATION JavaScript legacy connect can terminate the process on PGWire reset")
            else:
                assert "Legacy JS TCP rejected by PGWire" in r.stdout
        shell=Path("/private/tmp/vdb-ctest.wrVagY61/verify/release/vaultdb-shell")
        if shell.is_file():
            r=subprocess.run([str(shell),"127.0.0.1",str(pg)],input="SELECT 1;\nexit\n",text=True,capture_output=True,timeout=10)
            print("Legacy C++ shell exit",r.returncode, r.stdout[-600:], r.stderr[-300:])
            assert "Failed" in r.stdout+r.stderr or "GAME OVER" in r.stdout+r.stderr, (r.returncode,r.stdout,r.stderr)
    archive=root/"backup.tar.gz"
    cmd([str(bins/"vaultdb-backup"),"-mode","backup","-data",str(working/"data"),"-output",str(archive)],root)
    restored=root/"restored";restored.mkdir()
    cmd([str(bins/"vaultdb-backup"),"-mode","restore","-data",str(restored),"-output",str(archive)],root)
    reopen=root/"reopen";reopen.mkdir()
    with instance(reopen,bins/"vaultdb-server",restored) as (api,monitor,pg,mp):
        assert query(api,"SELECT id,name,age FROM users ORDER BY id;")["rows"]==[[1,"Alice",30],[2,"Bob",25]]
        print("offline backup + reopen SQL rows PASS")
    cmd([str(bins/"vaultdb-encrypt"),"status","-database",str(working/"data")],root)
print("DOCUMENTED LOCAL RUNTIME PASS")
