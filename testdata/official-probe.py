import json, os, sys, time, urllib.request, urllib.error
BASE=os.environ["GATEWAY"]+"/v1/openai/backend-api"
CK=open(os.environ["CPR_CLIENT_KEY_FILE"]).read().strip()
def post(path, body, auth=True):
    req=urllib.request.Request(BASE+path, data=json.dumps(body).encode(), method="POST", headers={"Content-Type":"application/json", **({"Authorization":"Bearer "+CK} if auth else {})})
    try:
        with urllib.request.urlopen(req, timeout=300) as r: return r.status, json.loads(r.read() or b"null")
    except urllib.error.HTTPError as e: return e.code, json.loads(e.read() or b"null")
def upload(path):
    size=os.path.getsize(path)
    s,t=post("/files",{"file_name":os.path.basename(path),"file_size":size,"use_case":"codex"})
    if s!=200: return None, (s,t)
    hdr=dict(t.get("upload_headers") or {}); hdr["x-ms-blob-type"]="BlockBlob"
    req=urllib.request.Request(t["upload_url"], data=open(path,"rb").read(), method="PUT", headers=hdr)
    urllib.request.urlopen(req, timeout=600).read()
    for _ in range(20):
        s,c=post(f"/files/{t['file_id']}/uploaded",{})
        if c.get("status")=="success": return {"file_id":t["file_id"],"download_url":c["download_url"]}, None
        time.sleep(2)
    return None,(s,c)
n=0
def call(name,args):
    global n; n+=1
    s,r=post("/ps/mcp",{"jsonrpc":"2.0","id":n,"method":"tools/call","params":{"name":"video_understanding."+name,"arguments":args}})
    return s,r
def summary(s,r):
    if r is None: return f"HTTP {s} empty"
    if "error" in r: return f"HTTP {s} ERROR {json.dumps(r['error'],ensure_ascii=False)[:300]}"
    res=r.get("result",{}); c=res.get("content",[])
    kinds=[x["type"] for x in c]; first=c[0].get("text","")[:350] if c else ""
    imgs=[x for x in c if x["type"]=="image"]
    dims=""
    if imgs:
        import base64,struct
        b=base64.b64decode(imgs[0]["data"]); 
        if b[:8]==b"\x89PNG\r\n\x1a\n": w,h=struct.unpack(">II",b[16:24]); dims=f" img0={w}x{h} {imgs[0].get('mimeType')}"
    return f"HTTP {s} isError={res.get('isError',False)} n={len(c)} kinds={kinds.count('image')}img/{kinds.count('audio')}aud/{kinds.count('text')}txt sc={'structuredContent' in res}{dims} :: {first}"
M=os.environ.get("MEDIA_DIR","media")+"/"
out={}
ref={}
for f in ["clip.mp4","clip.mov","clip.mkv","clip.webm","clip.avi","clip.ts","clip.flv","noaudio.mp4","long.mp4"]:
    up,err=upload(M+f)
    if not up: print(f"UPLOAD {f}: {err}"); continue
    s,r=call("get_metadata",{"path":up}); print(f"META {f}: {summary(s,r)}")
    ref[f]=(up, "sediment://"+up["file_id"])
json.dump({k:v[1] for k,v in ref.items()}, open("refs.json","w"))
sref=ref["clip.mp4"][1]
cases=[
 ("defaults",{"source_ref":sref}),
 ("frames only",{"source_ref":sref,"start":2,"end":4,"modalities":["frames"]}),
 ("audio only",{"source_ref":sref,"start":2,"end":4,"modalities":["audio"]}),
 ("metadata only []",{"source_ref":sref,"modalities":[]}),
 ("dup modalities",{"source_ref":sref,"modalities":["frames","frames"]}),
 ("bad modality",{"source_ref":sref,"modalities":["video"]}),
 ("res int 180",{"source_ref":sref,"start":0,"end":2,"resolution":180}),
 ("res int 2048",{"source_ref":sref,"start":0,"end":1,"resolution":2048}),
 ("res int 15",{"source_ref":sref,"resolution":15}),
 ("res obj",{"source_ref":sref,"start":0,"end":1,"resolution":{"width":320,"height":100}}),
 ("res str low",{"source_ref":sref,"resolution":"low"}),
 ("res float",{"source_ref":sref,"start":0,"end":1,"resolution":200.5}),
 ("fps 0",{"source_ref":sref,"fps":0}),
 ("fps 0.5",{"source_ref":sref,"fps":0.5}),
 ("fps 60",{"source_ref":sref,"start":0,"end":1,"fps":60}),
 ("fps 61",{"source_ref":sref,"fps":61}),
 ("start neg",{"source_ref":sref,"start":-1}),
 ("end<=start",{"source_ref":sref,"start":5,"end":5}),
 ("end beyond",{"source_ref":sref,"start":10,"end":100}),
 ("start beyond",{"source_ref":sref,"start":50,"end":60}),
 ("null end",{"source_ref":sref,"end":None}),
 ("bad cursor",{"source_ref":sref,"cursor":"zzz"}),
 ("bad ref pattern",{"source_ref":"sediment://abc"}),
 ("extra arg",{"source_ref":sref,"foo":1}),
 ("no source_ref",{"start":0}),
]
for name,args in cases:
    s,r=call("video_view",args); print(f"VIEW {name}: {summary(s,r)}")
# pagination on long video
lref=ref.get("long.mp4",(None,None))[1]
if lref:
    s,r=call("video_view",{"source_ref":lref,"fps":1,"modalities":["frames"]}); print("LONG p1:",summary(s,r))
    try:
        meta=json.loads(r["result"]["content"][0]["text"]); cur=meta.get("next_cursor"); print("LONG meta:",json.dumps(meta)[:400])
        if cur:
            s,r=call("video_view",{"source_ref":lref,"fps":1,"modalities":["frames"],"cursor":cur}); print("LONG p2:",summary(s,r))
            s,r=call("video_view",{"source_ref":lref,"fps":2,"modalities":["frames"],"cursor":cur}); print("LONG p2 changed fps:",summary(s,r))
    except Exception as e: print("LONG parse",e)
    s,r=call("video_view",{"source_ref":lref,"start":0,"end":130,"fps":1,"modalities":["audio"]}); print("LONG audio 130s:",summary(s,r))
# get_metadata rule checks
up=ref["clip.mp4"][0]
for name,args in [("meta extra fields",{"path":{**up,"file_name":"clip.mp4","mime_type":"video/mp4"}}),("meta missing url",{"path":{"file_id":up["file_id"]}}),("meta sediment as path",{"path":{"file_id":up["file_id"],"download_url":"x"}}),("meta source_ref",{"source_ref":sref})]:
    s,r=call("get_metadata",args); print(f"META {name}: {summary(s,r)}")
