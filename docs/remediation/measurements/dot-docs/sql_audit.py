#!/usr/bin/env python3
"""Extract fenced SQL statements from active top-level documentation for review.
Run with no arguments from any directory. SQL is not run by this script.
"""
from pathlib import Path
import json,re,sys

HERE=Path(__file__).resolve().parent
ROOT=HERE.parents[3]
FENCE=re.compile(r"^\x60{3}sql[^\n]*\n(.*?)^\x60{3}[ \t]*$",re.M|re.S)
TOKEN=re.compile(r"--[^\n]*|/\*.*?\*/|'(?:''|\\.|[^'])*'|\"(?:\"\"|\\.|[^\"])*\"|\$([A-Za-z_][A-Za-z_0-9]*)?\$|;",re.S)

def split_sql(body):
    pos=0; buf=""; out=[]
    while m:=TOKEN.search(body,pos):
        buf+=body[pos:m.start()]
        tok=m.group()
        pos=m.end()
        if tok.startswith("--") or tok.startswith("/*"):
            buf+=" "
        elif tok.startswith("$"):
            end=body.find(tok,pos)
            if end<0: raise ValueError(f"unclosed dollar quote {tok}")
            buf+=body[m.start():end+len(tok)];pos=end+len(tok)
        elif tok==";":
            if re.match(r"\s*CREATE\s+TRIGGER\b",buf,re.I) and not re.search(r"\bEND\s*$",buf,re.I):
                buf+=tok;continue
            if buf.strip():out.append(buf.strip()+";")
            buf=""
        else:buf+=tok
    buf+=body[pos:]
    if buf.strip():out.append(buf.strip()+";")
    return out

cases=[]
for f in sorted(list((ROOT/"docs").glob("*.md"))+[ROOT/"README.md",ROOT/"ARCHITECTURE.md",ROOT/"CONTRIBUTING.md",ROOT/"client/js/README.md",ROOT/"client/python/README.md"]):
    text=f.read_text()
    for block,m in enumerate(FENCE.finditer(text),1):
        for i,stmt in enumerate(split_sql(m[1]),1):
            cases.append({"file":f.relative_to(ROOT).as_posix(),"block":block,"line":text[:m.start()].count("\n")+1,"index":i,"sql":stmt})
# The function reference also has executable expressions in its Example
# table column. Supply SELECT / a disposable fixture for window expressions.
for line_no,line in enumerate((ROOT/"docs/functions.md").read_text().splitlines(),1):
    if not line.startswith("|"):continue
    cells=line.split("|")
    if len(cells)!=5:continue
    m=re.match(r"\s*`([^`]+)`",cells[3])
    if not m:continue
    example=m[1].strip()
    if not example.upper().startswith("SELECT "):
        if " OVER (" in example.upper():
            example="SELECT "+example+" FROM "+("employees" if "score" in example.lower() else "orders")
        else:example="SELECT "+example
    case={"file":"docs/functions.md","block":1000+line_no,"line":line_no,"index":1,"sql":example.rstrip(";")+";"}
    expect=re.search(r"→\s*(approximately\s+)?`([^`]+)`",cells[3])
    if expect and "UUID()" not in example.upper():
        expected=expect[2]
        case["expected"]="" if expected=="NULL" else expected.strip("'")
        case["approximate"]=bool(expect[1])
    cases.append(case)
json.dump(cases,sys.stdout,ensure_ascii=False,indent=2)
print()
