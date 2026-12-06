#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2026 yreidev 与贡献者（见 NOTICE）
# SPDX-License-Identifier: AGPL-3.0-only
# 复制或改写本文件须保留以上声明，并按 NOTICE 的署名条款注明出处：https://github.com/linguo2625469/workbuddy2api-panel

"""上游形态快照：静态提取（解包）与抓包导入，输出同一份 schema，支持跨版本 diff。

设计依据见 MAINTENANCE.md §5。核心判断是**解包给全集、抓包给实例**：
  - 静态提取能看到条件分支与默认值（`e.enterpriseId?.trim()&&(...)`、
    `YN` 常量兜底表），给出所有可能发出的头；
  - 抓包只有实际走到的分支和真实取值，但能给出**请求体键集合**与真实头名大小写。

除头与端点外，静态提取还收一份**事件码枚举**（`Events` 枚举块）：成长任务的判据
全在事件名上，而事件名不在头里、也不在端点里，属于独立一层。它一变，对应任务就
点不亮，所以必须纳入版本 diff（schema 2 起）。

两者写进同一个 shape 结构，因此 diff 逻辑只有一份。

用法:
  # 对比：当前客户端 vs 仓库里最新的静态快照（有漂移退出码 1）
  python tools/upstream-shape.py

  # 存档：把当前客户端形态写入 snapshots/upstream-shape/<version>.json
  python tools/upstream-shape.py --save

  # 顺带核对本网关实际出站的头（值形态不一致也算漂移）
  python tools/upstream-shape.py --ours

  # 从抓包导入一份 capture 形态（HAR；Sunny/mitmproxy 的 HAR 导出均可）
  python tools/upstream-shape.py --har capture.har --save

  # 指定来源：app.asar 直接读（不解整包）/ 已解包目录
  python tools/upstream-shape.py --asar "C:/Program Files/WorkBuddy/resources/app.asar"
  python tools/upstream-shape.py --src ../_wb_client

退出码: 0 无漂移 / 1 有漂移 / 2 执行失败（如客户端结构变了）
"""

import argparse
import glob
import hashlib
import io
import json
import os
import re
import struct
import subprocess
import sys

# schema 2：新增 events（事件码枚举）。schema 1 的快照没有 events，
# 对比时按「无基线」跳过事件层，不误报成上百条新增。
SCHEMA = 2
SNAPSHOT_DIR = os.path.join("snapshots", "upstream-shape")

DEFAULT_ASAR_CANDIDATES = [
    r"C:\Program Files\WorkBuddy\resources\app.asar",
    r"C:\Program Files (x86)\WorkBuddy\resources\app.asar",
    os.path.expanduser("~/AppData/Local/Programs/WorkBuddy/resources/app.asar"),
]

# 5.12.3 起安装目录改成版本化布局：`WorkBuddy\versions\<ver>\resources\app.asar`，上面三个固定
# 路径都不再有文件。这里按版本目录找最新的那个（版本号按数字段排序，取最大）。
VERSIONED_ASAR_GLOBS = [
    r"C:\Program Files\WorkBuddy\versions\*\resources\app.asar",
    r"C:\Program Files (x86)\WorkBuddy\versions\*\resources\app.asar",
    os.path.expanduser("~/AppData/Local/Programs/WorkBuddy/versions/*/resources/app.asar"),
]


def versioned_asar_candidate():
    import glob
    best, best_key = None, None
    for pat in VERSIONED_ASAR_GLOBS:
        for path in glob.glob(pat):
            key = tuple(int(x) for x in re.findall(r"\d+", path.split(os.sep)[-3])[:3])
            if best_key is None or key > best_key:
                best, best_key = path, key
    return best

# 静态提取的锚点：这几个函数名一变，说明客户端重构了，脚本必须报错而不是静默出空结果。
ANCHORS = [
    ("buildVlmGatewayHeaders", "function buildVlmGatewayHeaders"),
    ("applyGatewayHeaders", "function applyGatewayHeaders"),
    ("applyTraceHeaders", "function applyTraceHeaders"),
]

# 常量兜底表 `var XX=[[`Name`,`value`],...]`：变量名是压缩产物，5.8.3 叫 YN、
# 5.9.2 叫 VF，**不能写死**，否则每次发版都误报「客户端结构已变」。
# 认表内容而不是认名字：表里必然有 X-IDE-Type 这类兜底头。
# 标签仍沿用 "YN"，是为了和已存档的旧基线保持可比的 structure 键。
CONST_TABLE_LABEL = "YN"
CONST_TABLE_NEEDLE = "X-IDE-Type"
CONST_TABLE_RE = re.compile(r"var ([A-Za-z_$][\w$]*)=\[\[")


def find_const_table_var(src):
    """返回常量兜底表的变量名（找不到返回 None）。"""
    for m in CONST_TABLE_RE.finditer(src):
        if CONST_TABLE_NEEDLE in src[m.end():m.end() + 800]:
            return m.group(1)
    return None

# 事件码枚举所在的成员，按顺序尝试。
#
# 5.8.3 时枚举实体在 main/dev-env-override.js（server.js 只 require 它），
# 5.9.2 起搬到了 main/common3.js，而且块头的 `Events=` 名字没了——变成匿名导出的
# IIFE。所以这里不认成员名、也不认块头名字：先找哨兵成员，再往前回溯 IIFE 头。
# 5.11.3 又拆了一次：common3.js 缩成 34 字节的转出壳（只 re-export），枚举实体
# 落到 main/auth-loss-observer.js。新成员放最前（命中即返回），旧成员留着兜旧包。
EVENT_SOURCE_MEMBERS = [
    "main/auth-loss-observer.js",
    "main/common3.js",
    "main/server.js",
    "main/dev-env-override.js",
]

# 事件枚举块内用来确认「找对了块」的哨兵成员：存在才能确定块边界没变。
# 参数名（压缩后的 t / e / n）不写死，只锚成员名与码。
EVENT_SENTINEL = "ChatRequestSend=`chat_request_send`"
# IIFE 头：`X=function(p){return p.`
EVENT_ENUM_HEAD_RE = re.compile(r"=function\((\w)\)\{return \1\.")
# 哨兵往前回溯多远找块头（枚举块本体 5~10KB，留足余量）
EVENT_ENUM_HEAD_LOOKBACK = 20000
EVENT_ENUM_END = "}({})"

# 不在上面三个函数里、但最终一定发出去的头（VlmUpstream.send 在 fetch 前补）。
# 入站头还会被透传一层（qN 黑名单剔除 origin/authorization/accept-encoding 等），
# 那部分取决于调用方，不作为客户端形态的一部分。
SUPPLEMENT = {
    "Accept-Encoding": {"from": "VlmUpstream.send", "when": "always",
                        "value": {"kind": "const", "detail": "identity"}},
    "Authorization": {"from": "VlmUpstream.send", "when": "always",
                      "value": {"kind": "template", "detail": "Bearer <accessToken>"}},
}


# ---------------------------------------------------------------------------
# app.asar 读取（Chromium Pickle：只读需要的成员，不解 96MB 整包）
# ---------------------------------------------------------------------------
def read_asar_members(path, wanted):
    """从 asar 里只抽出 wanted 里的成员，返回 {成员名: 文本}。

    布局：[0]=4 [4]=pickleSize [8]=含 padding 的串长 [12]=JSON 真实长度
          16 起是 JSON，数据区起点 = 8 + pickleSize。
    """
    out = {}
    fd = os.open(path, os.O_RDONLY | getattr(os, "O_BINARY", 0))
    try:
        head = os.read(fd, 20)
        if len(head) < 20:
            raise SystemExit(f"{path} 不是合法 asar（头部不足 20 字节）")
        pickle_size = struct.unpack("<I", head[4:8])[0]
        json_len = struct.unpack("<I", head[12:16])[0]
        # 注意：读完 20 字节后文件指针停在 20，而 JSON 从 16 开始，必须回退
        os.lseek(fd, 16, os.SEEK_SET)
        header = json.loads(os.read(fd, json_len).decode("utf-8"))
        data_off = 8 + pickle_size

        def walk(node, prefix):
            for name, entry in (node.get("files") or {}).items():
                rel = f"{prefix}{name}"
                if entry.get("files"):
                    walk(entry, rel + "/")
                    continue
                if rel in wanted and entry.get("size") and not entry.get("unpacked"):
                    os.lseek(fd, data_off + int(entry["offset"]), os.SEEK_SET)
                    out[rel] = os.read(fd, int(entry["size"])).decode("utf-8", "replace")

        walk(header, "")
        return out
    finally:
        os.close(fd)


def load_static_source(args):
    """返回 (version, sources, meta)。sources 是 {asar 成员名: 文本}。

    回多个成员是因为事件枚举不在 server.js 里，而在它 require 的共享模块里
    （见 EVENT_SOURCE_MEMBERS）。调用方按需取用，缺哪个就是哪个不存在。
    """
    if args.src:
        d = args.src
        js_path = os.path.join(d, "main", "server.js")
        if not os.path.exists(js_path):
            raise SystemExit(f"{d} 下没有 main/server.js，--src 要指向已解包目录")
        sources = {}
        for member in EVENT_SOURCE_MEMBERS:
            p = os.path.join(d, member.replace("/", os.sep))
            if os.path.exists(p):
                sources[member] = io.open(p, encoding="utf-8", errors="replace").read()
        version, meta = "", {}
        pkg = os.path.join(d, "package.json")
        if os.path.exists(pkg):
            try:
                pj = json.load(io.open(pkg, encoding="utf-8", errors="replace"))
                version = pj.get("version", "")
                meta["package_name"] = pj.get("name", "")
            except Exception:
                pass
        return version, sources, meta

    asar = args.asar
    if not asar:
        for c in DEFAULT_ASAR_CANDIDATES:
            if os.path.exists(c):
                asar = c
                break
        if not asar:
            asar = versioned_asar_candidate()
    if not asar or not os.path.exists(asar):
        raise SystemExit(
            "找不到 WorkBuddy 的 app.asar。用 --asar 指定，或用 --src 指向已解包目录。"
        )

    wanted = set(EVENT_SOURCE_MEMBERS) | {"package.json"}
    mem = read_asar_members(asar, wanted)
    if "main/server.js" not in mem:
        raise SystemExit(f"{asar} 里没有 main/server.js，客户端结构可能已变")
    sources = {k: v for k, v in mem.items() if k != "package.json"}

    version = ""
    try:
        version = json.loads(mem.get("package.json", "{}")).get("version", "")
    except Exception:
        pass

    meta = {
        "asar_path": asar,
        "asar_size": os.path.getsize(asar),
        "asar_mtime": int(os.path.getmtime(asar)),
    }
    # asar 体积大，整包哈希太慢；取头 1MB + 尾部 1MB 做指纹足够判定「有没有换过包」。
    h = hashlib.sha256()
    with open(asar, "rb") as f:
        h.update(f.read(1024 * 1024))
        f.seek(max(0, os.path.getsize(asar) - 1024 * 1024))
        h.update(f.read(1024 * 1024))
    meta["asar_fingerprint"] = h.hexdigest()[:16]
    return version, sources, meta


# ---------------------------------------------------------------------------
# 表达式分类：把「值」压成可比较的形态，这是抓出「36 字符 vs 32 字符」的关键
# ---------------------------------------------------------------------------
def classify_expr(expr):
    """把 JS 表达式压成 {kind, detail}。kind 是跨版本可比的形态标签。"""
    e = (expr or "").strip()
    if not e:
        return {"kind": "unknown"}

    # 打包器会写成 `(0,W.randomBytes)(16).toString(`hex`)`，中间可能有 `)`，别写死
    m = re.search(r"randomBytes[^()]*\)?\((\d+)\)\.toString\([`'\"]?hex", e)
    if m:
        return {"kind": "hex", "detail": int(m.group(1)) * 2}
    if "randomUUID" in e:
        return {"kind": "uuid", "detail": 36}

    # 模板串里只剩常量 → const；含 ${} → template
    if e.startswith("`") and e.endswith("`") and "${" not in e:
        return {"kind": "const", "detail": e[1:-1]}
    if "${" in e:
        return {"kind": "template", "detail": e}

    # `x || `默认值`` / `x ?? `默认值`` 形态
    m = re.search(r"\|\|\s*`([^`]*)`\s*$", e) or re.search(r"\?\?\s*`([^`]*)`\s*$", e)
    if m:
        return {"kind": "input", "default": m.group(1)}
    if re.search(r"^e\.[A-Za-z]+(\?\.)?", e):
        return {"kind": "input"}
    return {"kind": "expr", "detail": e}


def classify_literal_value(val):
    """把**实际取值**压成形态标签，用于核对「我们发出去的值」和「官方声明」是否同形。"""
    v = (val or "").strip()
    if not v:
        return {"kind": "empty"}
    if re.fullmatch(r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}", v):
        return {"kind": "uuid", "detail": 36}
    if re.fullmatch(r"[0-9a-f]{32}", v):
        return {"kind": "hex", "detail": 32}
    if re.fullmatch(r"[0-9a-f]{16}", v):
        return {"kind": "hex", "detail": 16}
    if re.fullmatch(r"\d+\.\d+\.\d+([-+][\w.]+)?", v):
        return {"kind": "semver", "detail": v}
    if re.fullmatch(r"[0-9a-f]{32}-[0-9a-f]{16}-(0[01]|1[0-9a-f])", v):
        return {"kind": "w3c", "detail": "traceparent"}
    return {"kind": "const", "detail": v}


# ---------------------------------------------------------------------------
# 静态提取
# ---------------------------------------------------------------------------
def slice_between(src, start_marker, end_markers, limit=8000):
    i = src.find(start_marker)
    if i < 0:
        return None
    ends = [src.find(m, i + len(start_marker)) for m in end_markers]
    ends = [e for e in ends if e > 0]
    return src[i:min(ends)] if ends else src[i:i + limit]


def scan_value(seg, pos):
    """从 pos 开始读一个表达式，遇顶层 `,` / `)` / `}` / `;` 停止。"""
    depth, i, n = 0, pos, len(seg)
    while i < n:
        c = seg[i]
        if c in "([{":
            depth += 1
        elif c in ")]}":
            if depth == 0:
                break
            depth -= 1
        elif c == "," and depth == 0:
            break
        elif c == ";" and depth == 0:
            break
        i += 1
    return seg[pos:i]


def split_top_level(text, sep=","):
    """按顶层分隔符切分，忽略括号/花括号/字符串里的分隔符。"""
    parts, depth, cur, i, n = [], 0, [], 0, len(text)
    quote = None
    while i < n:
        c = text[i]
        if quote:
            cur.append(c)
            if c == quote and text[i - 1] != "\\":
                quote = None
            i += 1
            continue
        if c in "`'\"":
            quote = c
        elif c in "([{":
            depth += 1
        elif c in ")]}":
            depth -= 1
        elif c == sep and depth == 0:
            parts.append("".join(cur))
            cur = []
            i += 1
            continue
        cur.append(c)
        i += 1
    if cur:
        parts.append("".join(cur))
    return parts


def func_params(body):
    m = re.search(r"function\s+\w*\s*\(([^)]*)\)", body)
    if not m:
        return set()
    return {p.strip() for p in m.group(1).split(",") if p.strip()}


def local_aliases(body):
    """解析函数开头的 `let a=...,b=...;` 声明，得到 局部名 → 表达式。

    不解析这一步就会把 `X-IDE-Version: r` 记成 opaque，而 `r` 其实是
    `e.appVersion?.trim()||`0.0.0``——上一轮「X-IDE-Version 就是 0.0.0」
    的判断错误正是漏看了这层别名。
    """
    m = re.search(r"(?:let|var|const)\s+", body)
    if not m:
        return {}
    seg = scan_value(body, m.end())
    # scan_value 在顶层 `,` 停下，这里需要整条声明：从 m.end() 到下一个顶层 `;`
    start = m.end()
    depth, i = 0, start
    while i < len(body):
        c = body[i]
        if c in "([{":
            depth += 1
        elif c in ")]}":
            if depth == 0:
                break
            depth -= 1
        elif c == ";" and depth == 0:
            break
        i += 1
    decl = body[start:i]
    out = {}
    for chunk in split_top_level(decl):
        if "=" not in chunk:
            continue
        name, expr = chunk.split("=", 1)
        name = name.strip()
        if re.fullmatch(r"[A-Za-z_$][\w$]*", name):
            out[name] = expr.strip()
    return out


def resolve_alias(expr, aliases, params, depth=0):
    """把裸标识符替换成它的初始化表达式（最多 3 层），参数名保留不动。"""
    e = (expr or "").strip().rstrip(",")
    if depth > 3:
        return e
    if re.fullmatch(r"[A-Za-z_$][\w$]*", e):
        if e in aliases:
            return resolve_alias(aliases[e], aliases, params, depth + 1)
        return e
    # `r.acpConnectionId` 这类成员访问：解析前缀
    m = re.fullmatch(r"([A-Za-z_$][\w$]*)\.(\w+)", e)
    if m and m.group(1) in aliases and m.group(1) not in params:
        return f"{resolve_alias(aliases[m.group(1)], aliases, params, depth + 1)}.{m.group(2)}"
    return e


def enclosing_condition(body, pos):
    """判断某个赋值是否在 `cond && ( ... )` 组里，返回 `if xxx` 或 `always`。

    划重点：一个组里可能有多个赋值（企业号的 X-Enterprise-Id 与 X-Tenant-Id 共用一个
    条件），所以必须按括号回溯找组起点，不能只看紧跟的逗号。
    """
    depth, i = 0, pos - 1
    while i >= 0:
        c = body[i]
        if c == ")":
            depth += 1
        elif c == "(":
            if depth == 0:
                break
            depth -= 1
        i -= 1
    if i < 0:
        return "always"
    before = body[max(0, i - 60):i]
    # 条件后可能紧跟 `(`（5.9.2 改成 `e.userId?.trim()&&(t["X-User-Id"]=...)`）
    m = re.search(r"e\.(\w+)\?\.trim\(\)&&\s*\(?\s*$", before)
    if m:
        return f"if {m.group(1)}"
    # 其它条件形态（如 `x > 0 && (`）保留原文尾巴，便于人工判断
    m = re.search(r"([\w.$?\[\]]+\s*(?:&&|\|\|)\s*)$", before)
    return "conditional" if m else "always"


def classify_expr_ctx(expr, params):
    """带参数上下文的分类：裸标识符若是函数形参，标成 param 而不是 unknown expr。"""
    e = (expr or "").strip()
    if re.fullmatch(r"[A-Za-z_$][\w$]*", e) and e in params:
        return {"kind": "param", "detail": e}
    m = re.fullmatch(r"([A-Za-z_$][\w$]*)\.(\w+)", e)
    if m and m.group(1) in params:
        return {"kind": "param", "detail": e}
    return classify_expr(e)


def parse_build_headers(body):
    """`t["X-User-Id"]=...` 形式的对象赋值。

    5.8.3 是 `.set(...)` 之外的另一种写法：`n[`X-User-Id`]=...`（模板字符串键）；
    5.9.2 改成双引号 + 换了个变量名。所以变量名、引号类型都不能写死。
    """
    out = {}
    aliases = local_aliases(body)
    params = func_params(body)
    for m in re.finditer(r"[A-Za-z_$][\w$]*\[\s*[`\"']([^`\"']+)[`\"']\s*\]\s*=", body):
        name = m.group(1)
        eq = m.end() - 1
        expr = resolve_alias(scan_value(body, eq + 1), aliases, params)
        out[name] = {
            "from": "buildVlmGatewayHeaders",
            "when": enclosing_condition(body, m.start()),
            "value": classify_expr_ctx(expr, params),
        }
    return out


def parse_set_calls(body, fn):
    out = {}
    aliases = local_aliases(body)
    params = func_params(body)
    # 键的引号类型不写死：5.8.3 用模板串 `X`，5.9.2 用 "X"
    for m in re.finditer(r"\.set\(\s*[`\"']([^`\"']+)[`\"']\s*,", body):
        name = m.group(1)
        expr = resolve_alias(scan_value(body, m.end()), aliases, params)
        out[name] = {"from": fn, "when": "always", "value": classify_expr_ctx(expr, params)}
    return out


def parse_const_table(src):
    """`var XX=[[`Name`,`value`],...]`：常量兜底表，只在头未设置时生效。

    变量名由 find_const_table_var 嗅探（YN → VF …），表里也可能换引号类型。
    """
    var = find_const_table_var(src)
    if not var:
        return {}
    i = src.find("var " + var + "=")
    seg = src[i:i + 800]
    out = {}
    for m in re.finditer(r"\[\s*[`\"']([^`\"']+)[`\"']\s*,\s*[`\"']([^`\"']*)[`\"']\s*\]", seg):
        out[m.group(1)] = {"from": "YN(default)", "when": "if unset", "value": {"kind": "const", "detail": m.group(2)}}
    return out


def extract_endpoints(src):
    eps = set()
    for m in re.finditer(r"[`'\"](/(?:v\d+|api|plugin|openapi)/[A-Za-z0-9_\-/{}.:]*)['\"`]", src):
        eps.add(m.group(1))
    return sorted(eps)


def extract_events(sources):
    """抽取事件码枚举，返回 ({事件码: 成员名}, 来源成员)。

    客户端把它编成 TS 枚举的 IIFE，块头名与参数名都是压缩产物：
        5.8.3: Events=function(t){return t.UserAuthAction=`user_auth_action`,...}({})
        5.9.2: y=function(e){return e.UserAuthAction=`user_auth_action`,...}({})
    所以定位方式是：找哨兵成员 → 往前回溯 `=function(p){return p.` 取参数名 →
    往后截到 `}({})`。块内是纯字面量，这一步可靠。
    **不能用全文正则**——整包还有别的枚举（认证类型、插件状态）同样是
    ``p.X=`value` `` 形态，全文扫会把它们混进来，做出「多出来 20 个事件」的假结论。

    以事件码为键而不是成员名：判据是码，跨版本「成员名不变、码变了」抓不到，
    但「旧码消失 + 新码出现」照样能抓到，不会漏。
    """
    for member in EVENT_SOURCE_MEMBERS:
        src = sources.get(member)
        if not src:
            continue
        i = src.find(EVENT_SENTINEL)
        if i < 0:
            continue
        head = None
        for m in EVENT_ENUM_HEAD_RE.finditer(src, max(0, i - EVENT_ENUM_HEAD_LOOKBACK), i):
            head = m
        if head is None:
            continue
        end = src.find(EVENT_ENUM_END, i)
        if end < 0:
            continue
        param = head.group(1)
        block = src[head.start():end + len(EVENT_ENUM_END)]
        events = {}
        for m in re.finditer(r"\b" + re.escape(param) + r"\.([A-Za-z0-9_$]+)=`([a-z0-9_]{1,60})`", block):
            events[m.group(2)] = m.group(1)
        if events:
            return events, member
    return None, None


def gateway_event_codes():
    """扫本网关 Go 源码里上报的事件码。

    两种写法都要收，只认 `"eventCode": "xxx"` 会漏报：
      - 直接信封：`"eventCode": "chat_request_send"`
      - 走形参：  ReportWebEvent(a, "web_element_click", ...)   ← 第一个参数是账号
    漏一个的后果是差集看起来更"干净"，正好掩盖问题。
    """
    codes = set()
    for p in glob.glob(os.path.join("internal", "**", "*.go"), recursive=True):
        if p.endswith("_test.go"):
            continue
        try:
            txt = io.open(p, encoding="utf-8", errors="replace").read()
        except Exception:
            continue
        codes |= set(re.findall(r'"eventCode"\s*:\s*"([A-Za-z0-9_.:-]+)"', txt))
        codes |= set(re.findall(r'Report\w*\([^,()]+,\s*"([a-z][a-z0-9_]{2,60})"', txt))
    return sorted(codes)


def extract_static(version, sources, meta):
    server_js = sources.get("main/server.js", "")
    structure, missing = {}, []
    for label, marker in ANCHORS:
        structure[label] = marker in server_js
        if marker not in server_js:
            missing.append(label)
    # 常量兜底表的变量名是压缩产物（YN / VF / …），按表内容嗅探，不写死名字
    table_var = find_const_table_var(server_js)
    structure[CONST_TABLE_LABEL] = bool(table_var)
    if not table_var:
        missing.append(f"{CONST_TABLE_LABEL}(常量兜底表，找 {CONST_TABLE_NEEDLE})")
    if missing:
        raise SystemExit(
            "客户端结构已变，以下锚点找不到：" + ", ".join(missing) +
            "\n→ 说明官方重构了这几个函数，先改本脚本的 ANCHORS 再谈对比。"
        )

    build_body = slice_between(server_js, "function buildVlmGatewayHeaders", ["function applyGatewayHeaders"])
    gw_body = slice_between(server_js, "function applyGatewayHeaders",
                            ["function applyTraceHeaders", f"var {table_var}="])
    tr_body = slice_between(server_js, "function applyTraceHeaders", ["function requireAccessToken"])

    headers = {}
    # 顺序有意义：后面的覆盖前面的（YN 是「缺则填」，优先级最低，最后合并但只补缺）
    for part in (parse_build_headers(build_body), parse_set_calls(gw_body, "applyGatewayHeaders"),
                 parse_set_calls(tr_body, "applyTraceHeaders")):
        headers.update(part)
    for name, item in parse_const_table(server_js).items():
        headers.setdefault(name, item)
    # 这三个头不在上面三个函数里，由 VlmUpstream.send 在 fetch 前补：
    #   for (k,v of req.headers) qN.has(k)||r.set(...)   // 入站透传，qN 黑名单剔掉
    #   applyGatewayHeaders(...)
    #   r.set(`Accept-Encoding`,`identity`); r.set(`Authorization`,`Bearer ${token}`)
    # 漏了这层会数错头（24 + 2 + X-User-Id = 27）。
    for name, item in SUPPLEMENT.items():
        headers.setdefault(name, item)

    events, events_from = extract_events(sources)
    structure["Events"] = bool(events)
    if not events:
        # 一个都没抽到，说明枚举块形态变了（哨兵成员改名 / 打包方式变化）。
        # 静默出空 events 会让漂移检测永远报「无变化」，比报错更糟。
        raise SystemExit(
            "事件枚举抽不出来，客户端枚举结构可能已变：\n"
            f"  已尝试成员：{', '.join(EVENT_SOURCE_MEMBERS)}\n"
            f"  期望在块内找到 `{EVENT_SENTINEL}`，实际未命中\n"
            "→ 检查 EVENT_SOURCE_MEMBERS / EVENT_SENTINEL / EVENT_ENUM_HEAD_RE / EVENT_ENUM_END。"
        )
    if events_from:
        meta["events_from"] = events_from

    return {
        "schema": SCHEMA,
        "source": "static",
        "client_version": version,
        "meta": meta,
        "structure": structure,
        "endpoints": extract_endpoints(server_js),
        "headers": dict(sorted(headers.items(), key=lambda kv: kv[0].lower())),
        "events": dict(sorted(events.items())),
    }


# ---------------------------------------------------------------------------
# 抓包导入（HAR）
# ---------------------------------------------------------------------------
def ingest_har(path, host_filter=None):
    """把 HAR 里的请求压成形态：端点 + 头名→值形态 + 请求体键集合。"""
    doc = json.load(io.open(path, encoding="utf-8", errors="replace"))
    reqs = []
    for entry in (doc.get("log") or {}).get("entries") or []:
        req = entry.get("request") or {}
        url = req.get("url", "")
        m = re.match(r"https?://([^/]+)(/[^?#]*)", url)
        if not m:
            continue
        host, path_ = m.group(1), m.group(2)
        if host_filter and host_filter not in host:
            continue
        headers = {}
        for h in req.get("headers") or []:
            name = (h.get("name") or "").strip()
            if not name or name.startswith(":"):   # HTTP/2 伪头
                continue
            headers[name.lower()] = classify_literal_value(h.get("value"))
        body = {}
        text = ((req.get("postData") or {}).get("text") or "").strip()
        if text.startswith("{"):
            try:
                obj = json.loads(text)
                body["top"] = sorted(obj.keys())
                msgs = obj.get("messages") or []
                keys = set()
                for msg in msgs if isinstance(msgs, list) else []:
                    if isinstance(msg, dict):
                        keys |= set(msg.keys())
                if keys:
                    body["message"] = sorted(keys)
            except Exception:
                pass
        reqs.append({
            "host": host,
            "method": req.get("method", ""),
            "path": path_,
            "headers": dict(sorted(headers.items())),
            "body_keys": body,
        })
    # 同一 path 去重，取最完整的那条（头最多）
    best = {}
    for r in reqs:
        k = (r["method"], r["path"])
        if k not in best or len(r["headers"]) > len(best[k]["headers"]):
            best[k] = r
    return {
        "schema": SCHEMA,
        "source": "capture",
        "origin": os.path.basename(path),
        "requests": [best[k] for k in sorted(best)],
    }


# ---------------------------------------------------------------------------
# diff
# ---------------------------------------------------------------------------
FORM_EQUIV = {"uuid": {"uuid"}, "hex": {"hex"}}


def form_of(value):
    """官方声明形态 → 可比较的分类（hex 的位数单独比）。"""
    k = (value or {}).get("kind")
    if k in ("uuid", "hex", "const", "w3c"):
        return k
    return "opaque"


def diff_static(old, new):
    changes = []
    oh, nh = old.get("headers") or {}, new.get("headers") or {}
    for name in sorted(set(nh) - set(oh), key=str.lower):
        changes.append(("头新增", name, "—", describe(nh[name])))
    for name in sorted(set(oh) - set(nh), key=str.lower):
        changes.append(("头删除", name, describe(oh[name]), "—"))
    for name in sorted(set(oh) & set(nh), key=str.lower):
        a, b = oh[name], nh[name]
        fa, fb = form_of(a.get("value")), form_of(b.get("value"))
        if fa != fb:
            changes.append(("值形态变", name, describe(a), describe(b)))
        elif fa == "hex" and a["value"].get("detail") != b["value"].get("detail"):
            changes.append(("值长度变", name, describe(a), describe(b)))
        elif fa == "const" and a["value"].get("detail") != b["value"].get("detail"):
            changes.append(("常量变", name, describe(a), describe(b)))
        elif a.get("when") != b.get("when"):
            changes.append(("条件变", name, a.get("when"), b.get("when")))
        elif a.get("from") != b.get("from"):
            changes.append(("产出函数变", name, a.get("from"), b.get("from")))

    for ep in sorted(set(new.get("endpoints") or []) - set(old.get("endpoints") or [])):
        changes.append(("端点新增", ep, "—", "在客户端代码里出现"))
    for ep in sorted(set(old.get("endpoints") or []) - set(new.get("endpoints") or [])):
        changes.append(("端点消失", ep, "在客户端代码里出现", "—"))

    changes.extend(diff_events(old, new))

    for label, ok in (new.get("structure") or {}).items():
        if not ok:
            changes.append(("结构缺失", label, "存在", "找不到"))
    return changes


def diff_events(old, new):
    """事件码枚举的版本漂移。

    「事件消失」是最需要盯的一类：客户端不再发某个码，往往意味着服务端判据
    改从别处推断或直接下线。我们若还在发，任务就会静默点不亮（上报 200 但不计分）。
    """
    oe = old.get("events") or {}
    ne = new.get("events") or {}
    if not ne:
        return [("事件枚举缺失", "Events", f"{len(oe)} 个" if oe else "—", "解析不到")]
    if not oe:
        return []  # schema 1 基线没有事件层，跳过（main 会提示重建基线）
    changes = []
    for code in sorted(set(ne) - set(oe)):
        changes.append(("事件新增", code, "—", ne[code]))
    for code in sorted(set(oe) - set(ne)):
        changes.append(("事件消失", code, oe[code], "—"))
    return changes


def describe(item):
    if item is None:
        return "—"
    v = item.get("value") or {}
    s = form_of(v)
    if s == "hex":
        s += str(v.get("detail", "?"))
    elif s == "const":
        s += f"={v.get('detail')}"
    elif v.get("kind") == "input" and v.get("default"):
        s = f"input(默认 {v['default']})"
    elif v.get("kind") == "template":
        s = "template"
    return f"{s} [{item.get('from')}]"


def diff_capture(old, new):
    changes = []
    old_r = {(r["method"], r["path"]): r for r in old.get("requests") or []}
    new_r = {(r["method"], r["path"]): r for r in new.get("requests") or []}
    for k in sorted(set(new_r) - set(old_r)):
        changes.append(("请求新增", f"{k[0]} {k[1]}", "—", "抓到了新端点"))
    for k in sorted(set(old_r) - set(new_r)):
        changes.append(("请求消失", f"{k[0]} {k[1]}", "抓到过", "本次没抓到（可能只是没走到）"))
    for k in sorted(set(old_r) & set(new_r)):
        ho, hn = old_r[k]["headers"], new_r[k]["headers"]
        for name in sorted(set(hn) - set(ho)):
            changes.append(("头新增", f"{k[1]} {name}", "—", hn[name]["kind"]))
        for name in sorted(set(ho) - set(hn)):
            changes.append(("头消失", f"{k[1]} {name}", ho[name]["kind"], "—"))
        bo = old_r[k].get("body_keys") or {}
        bn = new_r[k].get("body_keys") or {}
        for layer in ("top", "message"):
            for key in sorted(set(bn.get(layer) or []) - set(bo.get(layer) or [])):
                changes.append(("body 键新增", f"{k[1]} body.{layer}.{key}", "—", "出现"))
            for key in sorted(set(bo.get(layer) or []) - set(bn.get(layer) or [])):
                changes.append(("body 键消失", f"{k[1]} body.{layer}.{key}", "出现", "—"))
    return changes


# ---------------------------------------------------------------------------
# 与「我们实际发出去的头」对账
# ---------------------------------------------------------------------------
def run_headers_dump():
    try:
        out = subprocess.check_output(["go", "run", "./cmd/headers-dump"], text=True)
    except Exception as e:
        return None, f"headers-dump 执行失败：{e}"
    got = {}
    for line in out.splitlines():
        m = re.match(r"^([A-Za-z0-9-]+):\s+(.+)$", line)
        if m:
            got[m.group(1)] = m.group(2).strip()
    return got, None


def diff_ours(official, ours):
    """官方声明形态 vs 我们实际发出的值形态。"""
    changes = []
    lower = {k.lower(): (k, v) for k, v in ours.items()}
    official_lower = {k.lower(): (k, v) for k, v in (official.get("headers") or {}).items()}

    for low, (name, item) in sorted(official_lower.items()):
        if low == "user-agent":
            if "user-agent" in lower:
                ua = lower["user-agent"][1]
                ver = official.get("client_version", "")
                if ver and f"WorkBuddy/{ver}" not in ua:
                    changes.append(("UA 版本段不符", "User-Agent", f"含 WorkBuddy/{ver}", ua))
            continue
        if item.get("when", "always") != "always":
            continue  # 条件头（企业/domain）取决于账号形态，不参与比对
        if low not in lower:
            changes.append(("少发", name, describe(item), "—"))
            continue
        actual = lower[low][1]
        want = item.get("value") or {}
        wk, got = form_of(want), classify_literal_value(actual)
        if wk == "opaque":
            continue
        if got["kind"] != wk:
            changes.append(("值形态不符", name, describe(item), f"{got['kind']}:{actual[:40]}"))
        elif wk == "hex" and want.get("detail") and got.get("detail") != want["detail"]:
            changes.append(("值长度不符", name, describe(item), f"{got['kind']}{got.get('detail')}"))
        elif wk == "const" and want.get("detail") != actual:
            changes.append(("常量不符", name, describe(item), actual))

    conditional = set()
    for low, (name, item) in official_lower.items():
        if item.get("when", "always") != "always":
            conditional.add(low)
    for low, (name, val) in sorted(lower.items()):
        if low not in official_lower:
            changes.append(("多发", name, "—", val))
    return changes, sorted(conditional)


def report_events_ours(official):
    """网关上报的事件码 vs 客户端事件枚举。只提示，不影响退出码。

    **不在枚举里不等于应该删**：实测（2026-10-22，5.8.3）静态可识别的 14 个码里
    有 9 个已不在客户端枚举内，但上报仍然有效、照常点亮任务——那是服务端自己维护的
    判据名，客户端只是不再在前端发。真正的用法是：某个任务突然点不亮时，先看它
    依赖的码是否在这一行里，再决定是判据改名还是行为链没走对。
    """
    if not official.get("events"):
        print("⚠️  基线快照没有事件层（schema 1），跳过事件对账；重新 --save 建基线")
        return
    ours = gateway_event_codes()
    if not ours:
        print("⚠️  没在 internal/ 下找到事件码，跳过事件对账")
        return
    known = set(official["events"])
    missing = [c for c in ours if c not in known]
    print(f"   事件码：静态可识别 {len(ours)} 个（事件链里以变量传入的码扫不到，"
          f"实际多于这个数），命中客户端枚举 {len(ours) - len(missing)} 个")
    if missing:
        print(f"   ⚠️  {len(missing)} 个不在客户端 {official.get('client_version', '')} 枚举内"
              f"（服务端判据名，通常应保留；点不亮时优先查这里）：")
        for c in missing:
            print(f"      · {c}")


# ---------------------------------------------------------------------------
# 快照读写
# ---------------------------------------------------------------------------
def snapshot_paths():
    if not os.path.isdir(SNAPSHOT_DIR):
        return []
    return sorted(glob.glob(os.path.join(SNAPSHOT_DIR, "*.json")))


def latest_static():
    """取版本号最高的 static 快照。版本号按数字段比较，不按字符串。"""
    best, best_key = None, None
    for p in snapshot_paths():
        try:
            d = json.load(io.open(p, encoding="utf-8"))
        except Exception:
            continue
        if d.get("source") != "static":
            continue
        key = tuple(int(x) for x in re.findall(r"\d+", str(d.get("client_version", "")))[:3])
        if best_key is None or key > best_key:
            best, best_key = d, key
    return best


def latest_capture():
    caps = []
    for p in snapshot_paths():
        try:
            d = json.load(io.open(p, encoding="utf-8"))
        except Exception:
            continue
        if d.get("source") == "capture":
            caps.append(d)
    return caps[-1] if caps else None


def save_path_of(shape):
    return os.path.join(SNAPSHOT_DIR, f"static-{shape.get('client_version') or 'unknown'}.json")


def save(shape, tag=""):
    os.makedirs(SNAPSHOT_DIR, exist_ok=True)
    if shape["source"] == "static":
        name = os.path.basename(save_path_of(shape))
    else:
        name = f"capture-{tag or shape.get('origin', 'har')}.json"
        name = re.sub(r"[^A-Za-z0-9_.-]", "-", name)
    path = os.path.join(SNAPSHOT_DIR, name)
    with io.open(path, "w", encoding="utf-8", newline="\n") as f:
        json.dump(shape, f, ensure_ascii=False, indent=2, sort_keys=False)
        f.write("\n")
    return path


# ---------------------------------------------------------------------------
def report(changes, title, detail_ok):
    if not changes:
        print(f"✅ {title}：无漂移")
        print(f"   {detail_ok}")
        return 0
    print(f"❌ {title}：{len(changes)} 处漂移")
    w1 = max(len(c[0]) for c in changes)
    w2 = max(len(str(c[1])) for c in changes)
    for kind, name, a, b in changes:
        print(f"   {kind:<{w1}}  {str(name):<{w2}}  {a}  →  {b}")
    return 1


def selftest(shape):
    """自检：手工制造各类漂移，确认每一种都能被抓到。

    一个抓不出漂移的检测器比没有更糟——它会给你「一致」的假结论。
    """
    import copy
    cases = []

    def add(label, mutate, want_kinds, base=None):
        s = copy.deepcopy(base or shape)
        mutate(s)
        got = {c[0] for c in diff_static(shape, s)}
        ok = want_kinds <= got
        cases.append((ok, label, sorted(got) or ["(无)"]))
        return s

    names = sorted(shape["headers"], key=str.lower)
    add("删掉一个头", lambda s: s["headers"].pop(names[0]), {"头删除"})
    add("新增一个头", lambda s: s["headers"].__setitem__(
        "X-New-Header", {"from": "test", "when": "always",
                         "value": {"kind": "const", "detail": "1"}}), {"头新增"})

    def to_hex(s):
        s["headers"][names[-1]] = {"from": "test", "when": "always",
                                   "value": {"kind": "hex", "detail": 32}}
    add("值形态 uuid→hex", to_hex, {"值形态变"})

    hexy = next(k for k, v in shape["headers"].items() if v["value"].get("kind") == "hex")

    def double_len(s):
        # 不能写死 16：可能挑到 hex16 的头（X-B3-ParentSpanId），改完没变化就测不出东西
        s["headers"][hexy]["value"]["detail"] = s["headers"][hexy]["value"]["detail"] * 2

    add("值长度翻倍", double_len, {"值长度变"})

    consty = next((k for k, v in shape["headers"].items()
                   if v["value"].get("kind") == "const" and v["when"] == "always"), None)
    if consty:
        add("常量改动", lambda s: s["headers"][consty]["value"].__setitem__("detail", "CHANGED"), {"常量变"})

    condy = next((k for k, v in shape["headers"].items() if v["when"] != "always"), None)
    if condy:
        add("条件头变必发", lambda s: s["headers"][condy].__setitem__("when", "always"), {"条件变"})

    add("端点新增", lambda s: s["endpoints"].append("/v2/chat/completions-v3"), {"端点新增"})

    if shape.get("events"):
        first = sorted(shape["events"])[0]
        add("事件码消失", lambda s: s["events"].pop(first), {"事件消失"})
        add("事件码新增", lambda s: s["events"].__setitem__("brand_new_event", "BrandNew"),
            {"事件新增"})
        add("事件层整块丢失", lambda s: s["events"].clear(), {"事件枚举缺失"})

    # 我们的出站头对账也要能报错：把 32 位 hex 改成 16 位必须被抓
    ours_ok, _ = run_headers_dump()
    if ours_ok:
        fake = dict(ours_ok)
        for k in fake:
            if re.fullmatch(r"[0-9a-f]{32}", fake[k]):
                fake[k] = fake[k][:16]
                break
        ch, _ = diff_ours(shape, fake)
        cases.append((any(c[0] == "值长度不符" for c in ch),
                      "出站头值长度不符", sorted({c[0] for c in ch}) or ["(无)"]))
        ch2, _ = diff_ours(shape, {k: v for k, v in ours_ok.items() if k.lower() != "x-trace-id"})
        cases.append((any(c[0] == "少发" for c in ch2), "出站头漏发",
                      sorted({c[0] for c in ch2}) or ["(无)"]))

    print("自检：")
    bad = 0
    for ok, label, got in cases:
        print(f"  {'✅' if ok else '❌'} {label:<18} 抓到 {got}")
        bad += 0 if ok else 1
    print(f"{len(cases)} 项，{len(cases) - bad} 通过" + ("" if not bad else f"，{bad} 失败"))
    return 0 if not bad else 2


def main():
    ap = argparse.ArgumentParser(add_help=True, description="上游形态快照与漂移检测")
    ap.add_argument("--save", action="store_true", help="把本次结果存档到 snapshots/upstream-shape/")
    ap.add_argument("--ours", action="store_true", help="顺带核对本网关的实际出站头")
    ap.add_argument("--har", metavar="PATH", help="从 HAR 抓包导入一份 capture 形态")
    ap.add_argument("--host", default="copilot.tencent.com", help="HAR 过滤的主机名（默认 copilot.tencent.com）")
    ap.add_argument("--asar", metavar="PATH", help="app.asar 路径（默认自动查找）")
    ap.add_argument("--src", metavar="DIR", help="已解包目录（含 main/server.js），跳过解包")
    ap.add_argument("--baseline", metavar="PATH", help="指定对比基线 JSON（默认取最新快照）")
    ap.add_argument("--list", action="store_true", help="列出已有快照")
    ap.add_argument("--selftest", action="store_true", help="自检：制造各类漂移确认都能抓到")
    ap.add_argument("--watch", action="store_true",
                    help="每日入口：版本没变就一行退出（0），变了才跑完整对比")
    args = ap.parse_args()

    if args.list:
        ps = snapshot_paths()
        if not ps:
            print("还没有快照。先跑 --save 建基线。")
        for p in ps:
            d = json.load(io.open(p, encoding="utf-8"))
            extra = d.get("client_version") or d.get("origin") or ""
            n = len(d.get("headers") or d.get("requests") or {})
            print(f"  {p}  {d.get('source')}  {extra}  条目 {n}")
        return 0

    # ---- 抓包导入模式 ----
    if args.har:
        shape = ingest_har(args.har, args.host)
        if not shape["requests"]:
            raise SystemExit(f"{args.har} 里没有匹配 {args.host} 的请求")
        base = latest_capture()
        if args.baseline:
            base = json.load(io.open(args.baseline, encoding="utf-8"))
        if args.save:
            print(f"已存档 {save(shape, tag=os.path.splitext(os.path.basename(args.har))[0])}")
        if not base:
            print(f"首次抓包形态：{len(shape['requests'])} 条请求，无基线可对比")
            return 0
        return report(diff_capture(base, shape),
                      f"抓包形态 vs {base.get('origin', '上一份')}",
                      f"{len(shape['requests'])} 条请求")

    # ---- 静态提取模式 ----
    version, sources, meta = load_static_source(args)
    shape = extract_static(version, sources, meta)

    if args.watch:
        base = latest_static()
        # schema 升级后旧基线缺事件层，同版本也不能跳过，否则事件层永远建不起来。
        if base and base.get("client_version") == version and "events" in base:
            # 版本没变：同版本的静态提取结果必然逐字节相同，直接跳过全部重活。
            print(f"客户端 {version} 未变（基线 {os.path.basename(save_path_of(base))}），跳过")
            return 0
        print(f"客户端版本变化：{base.get('client_version') if base else '(无基线)'} → {version}")
        rc = report(diff_static(base, shape) if base else [],
                    f"静态形态 → {version}", f"{len(shape['headers'])} 个头")
        return rc

    if args.selftest:
        return selftest(shape)

    rc = 0
    if args.save:
        print(f"已存档 {save(shape)}")

    base = json.load(io.open(args.baseline, encoding="utf-8")) if args.baseline else latest_static()
    if base is None:
        print(f"客户端 {version or '未知版本'}：{len(shape['headers'])} 个头、"
              f"{len(shape['endpoints'])} 个端点、{len(shape.get('events') or {})} 个事件码。")
        print("还没有基线快照，本次只输出不对比。加 --save 建基线。")
    else:
        if "events" not in base:
            print("ℹ️  基线是 schema 1（没有事件层），本次跳过事件对比。"
                  "加 --save 覆盖基线后，事件码漂移才会被检测。")
        title = f"静态形态 {base.get('client_version')} → {version or '未知'}"
        rc |= report(diff_static(base, shape), title,
                     f"{len(shape['headers'])} 个头、{len(shape['endpoints'])} 个端点、"
                     f"{len(shape.get('events') or {})} 个事件码、"
                     f"结构锚点 {sum(1 for v in shape['structure'].values() if v)}/{len(shape['structure'])}")

    if args.ours:
        ours, err = run_headers_dump()
        if err:
            print(f"⚠️  {err}")
            rc |= 2
        else:
            ch, cond = diff_ours(shape, ours)
            rc |= report(ch, f"本网关出站头 vs 官方 {version or ''}",
                         f"已比 {len(ours)} 个头；条件头 {len(cond)} 个按账号形态跳过")
        report_events_ours(shape)
    return rc


if __name__ == "__main__":
    sys.exit(main())
