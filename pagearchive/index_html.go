package pagearchive

import "strings"

// indexPageHTML is the small status/usage page served at GET /. It documents
// the two-layer archive HTTP API for operators and verification probes.
func indexPageHTML(instanceID string) string {
	return strings.ReplaceAll(indexPageTemplate, "{{INSTANCE_ID}}", instanceID)
}

const indexPageTemplate = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>pagearchive · 整页留份两层归档</title>
<style>
* { box-sizing: border-box; }
body { margin: 0; background: #f5f6f8; color: #1f2329; font: 15px/1.7 -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Microsoft YaHei", sans-serif; }
.page { max-width: 960px; margin: 0 auto; padding: 28px 16px 56px; }
h1 { margin: 0 0 4px; font-size: 24px; }
.sub { color: #646a73; margin: 0 0 20px; }
.badge { display: inline-block; padding: 2px 10px; border-radius: 999px; background: #eef3ff; color: #165dff; font-size: 12px; margin-left: 8px; }
.grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(280px, 1fr)); gap: 14px; }
.card { background: #fff; border: 1px solid #e5e6eb; border-radius: 12px; padding: 18px; box-shadow: 0 1px 2px rgba(31,35,41,.04); }
.card h2 { margin: 0 0 10px; font-size: 16px; }
.mono { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
code { background: #f2f3f5; border-radius: 4px; padding: 1px 6px; font-size: 13px; }
pre { background: #1f2329; color: #d4d7de; border-radius: 8px; padding: 12px; overflow-x: auto; font-size: 12.5px; line-height: 1.6; }
label { display: block; font-size: 13px; color: #4e5969; margin: 8px 0 4px; }
input[type=text], textarea { width: 100%; padding: 8px 10px; border: 1px solid #c9cdd4; border-radius: 8px; font: inherit; }
button { margin-top: 10px; padding: 8px 16px; border: 0; border-radius: 8px; background: #165dff; color: #fff; font-size: 14px; cursor: pointer; }
button.secondary { background: #fff; color: #165dff; border: 1px solid #165dff; }
#out { margin-top: 12px; white-space: pre-wrap; word-break: break-all; max-height: 260px; overflow: auto; }
a { color: #165dff; }
ul { margin: 6px 0; padding-left: 20px; }
</style>
</head>
<body>
<div class="page">
  <h1>整页留份 · pagearchive <span class="badge">实例 {{INSTANCE_ID}}</span></h1>
  <p class="sub">两层结构：Layer 1 到达序预热队列与热缓存；Layer 2 原子提交的持久底本，按地址归拢、重启可接、超限淘汰最旧、可导入早期单档。</p>
  <div class="grid">
    <div class="card">
      <h2>取一页（缺失才现算）</h2>
      <label for="url">文章地址 URL</label>
      <input id="url" type="text" value="https://content.example/articles/1001">
      <button onclick="fetchPage()">打开整页</button>
      <p style="margin:10px 0 0;font-size:13px;color:#646a73">响应头 <code>X-Page-Source</code> 标明来源：<code>warm</code> / <code>base</code> / <code>rendered</code> / <code>merged</code>。</p>
    </div>
    <div class="card">
      <h2>按到达顺序预热一批</h2>
      <label for="urls">每行一个 URL（按行序入队）</label>
      <textarea id="urls" rows="4">https://content.example/articles/2001
https://content.example/articles/2002
https://content.example/articles/2003</textarea>
      <button onclick="preheat(false)">入队预热</button>
      <button class="secondary" onclick="preheat(true)">同步跑完</button>
    </div>
    <div class="card">
      <h2>状态与队列</h2>
      <ul class="mono">
        <li><a href="/healthz" target="_blank">GET /healthz</a></li>
        <li><a href="/stats" target="_blank">GET /stats</a></li>
        <li><a href="/queue" target="_blank">GET /queue</a></li>
        <li>POST /import 上传早期单档</li>
      </ul>
      <button class="secondary" onclick="showJSON('/stats')">查看统计</button>
      <button class="secondary" onclick="showJSON('/queue')">查看队列</button>
    </div>
  </div>
  <pre id="out">结果会显示在这里。</pre>
</div>
<script>
const out = document.getElementById('out');
function show(text){ out.textContent = typeof text === 'string' ? text : JSON.stringify(text, null, 2); }
async function showJSON(path){ const r = await fetch(path); show(await r.text()); }
async function fetchPage(){
  const url = document.getElementById('url').value.trim();
  const r = await fetch('/page?url=' + encodeURIComponent(url));
  const source = r.headers.get('X-Page-Source');
  if (!r.ok) { show('HTTP ' + r.status + '\n' + await r.text()); return; }
  const html = await r.text();
  show('HTTP ' + r.status + '  X-Page-Source=' + source + '  bytes=' + html.length + '\n\n' + html.slice(0, 1200) + (html.length > 1200 ? '\n...' : ''));
}
async function preheat(wait){
  const urls = document.getElementById('urls').value.split('\n').map(s => s.trim()).filter(Boolean);
  const r = await fetch('/preheat' + (wait ? '?wait=1' : ''), {
    method: 'POST', headers: {'Content-Type': 'application/json'},
    body: JSON.stringify({urls, wait})
  });
  show('HTTP ' + r.status + '\n' + await r.text());
}
</script>
</body>
</html>
`
