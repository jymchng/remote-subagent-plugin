"""Canned model for protocol tests of real agents: Anthropic Messages and OpenAI Responses, streaming.
Last user text: 'CALL <tool suffix> <json>' -> a tool call, 'SLEEP n' -> n seconds first, 'SAY x' -> x, else 'OK'."""
import json,re,sys,time,http.server,socketserver
LOG=open(sys.argv[2],'a',1)
def plan(user,tools,got):
    if got is not None: return 'text','RESULT '+got[:600]
    lines=[l for l in user.split('\n') if re.match(r'(SLEEP|CALL|SAY) ',l)]
    if lines: user=lines[-1]
    m=re.search(r'SLEEP (\d+)',user)
    if m: time.sleep(int(m[1]))
    m=re.search(r'CALL (\S+) (\{.*\})',user)
    if m:
        t=[t for t in tools if t.endswith(m[1])]
        if t: return 'tool',(t[0],m[2])
        return 'text','NO TOOL '+m[1]+' in '+','.join(tools)[:1500]
    m=re.search(r'SAY ([^\n]+)',user)
    return 'text',m[1] if m else 'OK'
def txt(c): return c if isinstance(c,str) else '\n'.join(b.get('text','') for b in c if b.get('type') in('text','input_text','output_text'))
class H(http.server.BaseHTTPRequestHandler):
    protocol_version='HTTP/1.1'
    def log_message(s,*a): pass
    def do_GET(s):
        b=b'{"object":"list","data":[{"id":"stub","object":"model"}],"models":[]}'; s.send_response(200); s.send_header('content-type','application/json'); s.send_header('content-length',str(len(b))); s.end_headers(); s.wfile.write(b)
    def ev(s,t,d):
        d['type']=t; s.wfile.write(('event: %s\ndata: %s\n\n'%(t,json.dumps(d))).encode()); s.wfile.flush()
    def do_POST(s):
        d=json.loads(s.rfile.read(int(s.headers['content-length']))); 
        if 'count_tokens' in s.path:
            b=b'{"input_tokens":10}'; s.send_response(200); s.send_header('content-length',str(len(b))); s.end_headers(); s.wfile.write(b); return
        user='';got=None;names=[]
        if s.path.split('?')[0].endswith('/messages'):
            for m in d['messages']:
                if m['role']!='user': continue
                r=[b for b in m['content'] if isinstance(b,dict) and b.get('type')=='tool_result'] if isinstance(m['content'],list) else []
                t=txt(m['content'])
                if r: got=txt(r[-1].get('content') or '')
                t=re.sub(r'(?s)<system-reminder>.*?</system-reminder>','',t)
                if t.strip(): user=t
                if t.strip() and not r: got=None
            names=[t['name'] for t in d.get('tools',[])]
        else:
            for m in d['input']:
                if m.get('type')=='function_call_output': o=m['output']; got=o if isinstance(o,str) else txt(o)
                elif m.get('role')=='user': user=txt(m['content']); got=None
            for t in d.get('tools',[]):
                if t.get('type')=='namespace': names+=[t['name']+'\0'+x['name'] for x in t.get('tools',[])]
                elif 'name' in t: names.append(t['name'])
        LOG.write(json.dumps({'path':s.path,'user':user[-3000:],'got':got,'tools':names,'keys':sorted(d)})+'\n')
        try: k,v=plan(user,names,got)
        except Exception as e: k,v='text','ERR %r'%e
        s.send_response(200); s.send_header('content-type','text/event-stream'); s.send_header('connection','close'); s.close_connection=True
        if not d.get('stream'):
            s.end_headers(); c=[{'type':'text','text':v}] if k=='text' else [{'type':'tool_use','id':'t1','name':v[0],'input':json.loads(v[1])}]
            s.wfile.write(json.dumps({'id':'m','type':'message','role':'assistant','model':'stub','content':c,'stop_reason':'end_turn','usage':{'input_tokens':1,'output_tokens':1}}).encode()); return
        s.end_headers(); tid='t%d'%int(time.time()*1000)
        if s.path.split('?')[0].endswith('/messages'):
            s.ev('message_start',{'message':{'id':'m','type':'message','role':'assistant','model':'stub','content':[],'stop_reason':None,'usage':{'input_tokens':9,'output_tokens':1}}})
            if k=='text':
                s.ev('content_block_start',{'index':0,'content_block':{'type':'text','text':''}}); s.ev('content_block_delta',{'index':0,'delta':{'type':'text_delta','text':v}})
            else:
                s.ev('content_block_start',{'index':0,'content_block':{'type':'tool_use','id':tid,'name':v[0],'input':{}}}); s.ev('content_block_delta',{'index':0,'delta':{'type':'input_json_delta','partial_json':v[1]}})
            s.ev('content_block_stop',{'index':0}); s.ev('message_delta',{'delta':{'stop_reason':'end_turn' if k=='text' else 'tool_use'},'usage':{'output_tokens':3}}); s.ev('message_stop',{})
        else:
            if k=='text': it={'type':'message','id':'i'+tid,'role':'assistant','content':[{'type':'output_text','text':v,'annotations':[]}]}
            else:
                it={'type':'function_call','id':'i'+tid,'call_id':tid,'name':v[0].split('\0')[-1],'arguments':v[1]}
                if '\0' in v[0]: it['namespace']=v[0].split('\0')[0]
            s.ev('response.created',{'response':{'id':'r'}}); s.ev('response.output_item.done',{'output_index':0,'item':it})
            s.ev('response.completed',{'response':{'id':'r','output':[it],'usage':{'input_tokens':9,'input_tokens_details':None,'output_tokens':1,'output_tokens_details':None,'total_tokens':10}}})
class S(socketserver.ThreadingMixIn,http.server.HTTPServer): daemon_threads=True
S(('127.0.0.1',int(sys.argv[1])),H).serve_forever()
