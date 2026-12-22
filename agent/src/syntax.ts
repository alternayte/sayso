import { lstatSync, readdirSync, readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { extname, join, posix, relative, sep } from "node:path";
import { Language, type Node, Parser } from "web-tree-sitter";

/** Lang is a grammar of the syntax index. */
export type Lang = "go" | "typescript" | "tsx" | "javascript" | "csharp";

/** Family groups the languages whose names can refer to each other. */
export type Family = "go" | "js" | "csharp";

const extensions: Record<string, Lang> = {
  ".go": "go",
  ".ts": "typescript",
  ".mts": "typescript",
  ".cts": "typescript",
  ".tsx": "tsx",
  ".js": "javascript",
  ".mjs": "javascript",
  ".cjs": "javascript",
  ".jsx": "javascript",
  ".cs": "csharp",
};

export function langOf(path: string): Lang | undefined {
  return extensions[extname(path).toLowerCase()];
}

export function familyOf(lang: Lang): Family {
  return lang === "go" ? "go" : lang === "csharp" ? "csharp" : "js";
}

const grammars: Record<Lang, string> = {
  go: "tree-sitter-go/tree-sitter-go.wasm",
  typescript: "tree-sitter-typescript/tree-sitter-typescript.wasm",
  tsx: "tree-sitter-typescript/tree-sitter-tsx.wasm",
  javascript: "tree-sitter-javascript/tree-sitter-javascript.wasm",
  csharp: "tree-sitter-c-sharp/tree-sitter-c_sharp.wasm",
};

/** skipDirs are folders of generated and third-party code. */
export const skipDirs = new Set([
  "node_modules",
  "vendor",
  "bin",
  "obj",
  "dist",
  ".git",
  ".sayso-tests",
]);

export const maxFileBytes = 1 << 20;

/** globRegExp turns an overlay ignore pattern into a regular expression. */
export function globRegExp(glob: string): RegExp {
  let re = "";
  for (let i = 0; i < glob.length; i++) {
    const ch = glob[i]!;
    if (ch === "*" && glob[i + 1] === "*") {
      i++;
      if (glob[i + 1] === "/") {
        i++;
        re += "(?:.*/)?";
      } else re += ".*";
    } else if (ch === "*") re += "[^/]*";
    else if (ch === "?") re += "[^/]";
    else re += ch.replace(/[.+^${}()|[\]\\]/g, "\\$&");
  }
  return new RegExp(`^${re}(?:/.*)?$`);
}

/** sourceFiles lists the indexed files of dir, relative and with / separators. */
export function sourceFiles(dir: string, ignore: string[] = []): string[] {
  const ignored = ignore.map(globRegExp);
  const out: string[] = [];
  const walk = (d: string) => {
    let names: string[];
    try {
      names = readdirSync(d).sort();
    } catch {
      return;
    }
    for (const n of names) {
      const full = join(d, n);
      const rel = relative(dir, full).split(sep).join(posix.sep);
      if (ignored.some((r) => r.test(rel))) continue;
      // Symbolic links are not followed: they can point outside the checkout.
      const st = lstatSync(full, { throwIfNoEntry: false });
      if (!st) continue;
      if (st.isDirectory()) {
        if (!skipDirs.has(n)) walk(full);
      } else if (st.isFile() && st.size <= maxFileBytes && langOf(n))
        out.push(rel);
    }
  };
  walk(dir);
  return out;
}

/** Loc is one place in the head checkout. line is 1-based. */
export interface Loc {
  path: string;
  line: number;
  /** fn is the enclosing function, when there is one. */
  fn?: string;
}

interface Decl {
  name: string;
  kind: string;
  loc: Loc;
}

interface TypeInfo {
  name: string;
  loc?: Loc;
  methods: Map<string, Loc>;
  implements: Set<string>;
}

interface IfaceInfo {
  name: string;
  loc: Loc;
  methods: string[];
}

interface FnRange {
  start: number;
  end: number;
  name: string;
}

const identTypes = new Set([
  "identifier",
  "field_identifier",
  "type_identifier",
  "property_identifier",
  "shorthand_property_identifier",
  "shorthand_property_identifier_pattern",
  "private_property_identifier",
]);

const declTypes: Record<Family, Record<string, string>> = {
  go: {
    function_declaration: "func",
    method_declaration: "method",
    type_spec: "type",
    type_alias: "type",
    const_spec: "const",
    var_spec: "var",
    method_elem: "method",
    field_declaration: "field",
  },
  js: {
    function_declaration: "function",
    generator_function_declaration: "function",
    class_declaration: "class",
    abstract_class_declaration: "class",
    interface_declaration: "interface",
    type_alias_declaration: "type",
    enum_declaration: "enum",
    method_definition: "method",
    method_signature: "method",
    abstract_method_signature: "method",
    property_signature: "property",
    public_field_definition: "field",
    field_definition: "field",
    variable_declarator: "variable",
  },
  csharp: {
    class_declaration: "class",
    struct_declaration: "struct",
    record_declaration: "record",
    interface_declaration: "interface",
    enum_declaration: "enum",
    delegate_declaration: "delegate",
    method_declaration: "method",
    constructor_declaration: "constructor",
    property_declaration: "property",
    local_function_statement: "function",
    enum_member_declaration: "enum member",
    variable_declarator: "variable",
  },
};

const callTypes: Record<Family, Record<string, string>> = {
  go: { call_expression: "function" },
  js: { call_expression: "function", new_expression: "constructor" },
  csharp: {
    invocation_expression: "function",
    object_creation_expression: "type",
  },
};

const fnTypes: Record<Family, Set<string>> = {
  go: new Set(["function_declaration", "method_declaration"]),
  js: new Set([
    "function_declaration",
    "generator_function_declaration",
    "method_definition",
    "function_expression",
    "arrow_function",
  ]),
  csharp: new Set([
    "method_declaration",
    "constructor_declaration",
    "local_function_statement",
    "property_declaration",
  ]),
};

const classTypes = new Set([
  "class_declaration",
  "abstract_class_declaration",
  "struct_declaration",
  "record_declaration",
  "interface_declaration",
]);

/** lastName is the last identifier of a callee or type text, without type arguments. */
export function lastName(text: string): string | undefined {
  let t = text.trim();
  for (;;) {
    const s = t.replace(/\s*(<[^<>]*>|\[[^[\]]*\])\s*$/, "");
    if (s === t) break;
    t = s;
  }
  return t.match(/([A-Za-z_$À-￿][\w$À-￿]*)$/)?.[1];
}

function enclosingClass(n: Node): string | undefined {
  for (let p = n.parent; p; p = p.parent)
    if (classTypes.has(p.type)) return p.childForFieldName("name")?.text;
  return undefined;
}

/** goReceiver is the type name of a Go method receiver. */
function goReceiver(n: Node): string | undefined {
  const r = n.childForFieldName("receiver");
  const t = r?.namedChildren[0]?.childForFieldName("type");
  return t ? lastName(t.text.replace(/^\*/, "")) : undefined;
}

function fnName(n: Node, fam: Family): string | undefined {
  const name = n.childForFieldName("name")?.text;
  if (n.type === "method_declaration" && fam === "go") {
    const r = goReceiver(n);
    return r ? `${r}.${name}` : name;
  }
  if (name) {
    const cls =
      n.type === "method_definition" ||
      n.type === "method_declaration" ||
      n.type === "constructor_declaration" ||
      n.type === "property_declaration"
        ? enclosingClass(n)
        : undefined;
    return cls ? `${cls}.${name}` : name;
  }
  // An anonymous function takes the name it is assigned to.
  const p = n.parent;
  if (p?.type === "variable_declarator")
    return p.childForFieldName("name")?.text;
  if (p?.type === "pair") return p.childForFieldName("key")?.text;
  if (p?.type === "assignment_expression")
    return lastName(p.childForFieldName("left")?.text ?? "");
  return undefined;
}

/**
 * SyntaxIndex matches symbols by name and syntax (code intelligence spec).
 * It parses files only; it runs no process and no repository code.
 */
/** IndexTool is a code intelligence tool that the syntax index answers. */
export type IndexTool =
  "definition" | "references" | "callers" | "implementations";

/** syntaxQueries are the methods that the index worker answers. */
export const syntaxQueries = ["lookup", "enclose", "column"] as const;
export type SyntaxQuery = (typeof syntaxQueries)[number];

/** dedupe keeps the first location of each path and line. */
export function dedupe(all: Loc[]): Loc[] {
  const seen = new Set<string>();
  return all.filter((l) => {
    const k = `${l.path}:${l.line}`;
    if (seen.has(k)) return false;
    seen.add(k);
    return true;
  });
}

export class SyntaxIndex {
  files = 0;
  private dir = "";
  private langs = new Map<Lang, Language>();
  private decls = new Map<string, Decl[]>();
  private refs = new Map<string, Loc[]>();
  private calls = new Map<string, Loc[]>();
  private ifaces = new Map<string, IfaceInfo[]>();
  private types = new Map<string, TypeInfo>();
  private fns = new Map<string, FnRange[]>();

  static async build(dir: string, ignore: string[] = []): Promise<SyntaxIndex> {
    await Parser.init();
    const idx = new SyntaxIndex();
    idx.dir = dir;
    const parser = new Parser();
    for (const path of sourceFiles(dir, ignore)) {
      const lang = langOf(path)!;
      parser.setLanguage(await idx.language(lang));
      let text: string;
      try {
        text = readFileSync(join(dir, path), "utf8");
      } catch {
        continue;
      }
      const tree = parser.parse(text);
      if (!tree) continue;
      idx.add(path, familyOf(lang), tree.rootNode);
      tree.delete();
      idx.files++;
    }
    parser.delete();
    return idx;
  }

  private async language(lang: Lang): Promise<Language> {
    let l = this.langs.get(lang);
    if (!l) {
      const require = createRequire(import.meta.url);
      l = await Language.load(require.resolve(grammars[lang]));
      this.langs.set(lang, l);
    }
    return l;
  }

  /**
   * lookup answers one tool by name: the locations without duplicates, at
   * most max of them with their enclosing function, and the total count.
   */
  lookup(
    tool: IndexTool,
    name: string,
    fam: Family,
    max: number,
  ): { total: number; locs: Loc[] } {
    const all = dedupe(this[tool](name, fam));
    return {
      total: all.length,
      locs: all
        .slice(0, max)
        .map((l) => (l.fn ? l : { ...l, fn: this.enclosing(l.path, l.line) })),
    };
  }

  /** enclose names the enclosing function of each location. */
  enclose(locs: Loc[]): (string | undefined)[] {
    return locs.map((l) => this.enclosing(l.path, l.line));
  }

  /**
   * column is the 0-based column of the identifier name on a line, from the
   * syntax tree, so a name in a string or a comment does not count.
   */
  async column(
    path: string,
    line: number,
    name: string,
  ): Promise<number | undefined> {
    const lang = langOf(path);
    if (!lang) return undefined;
    let text: string;
    try {
      text = readFileSync(join(this.dir, path), "utf8");
    } catch {
      return undefined;
    }
    const parser = new Parser();
    parser.setLanguage(await this.language(lang));
    const tree = parser.parse(text);
    parser.delete();
    if (!tree) return undefined;
    try {
      const row = line - 1;
      const lineStart =
        row === 0 ? 0 : text.split("\n", row).join("\n").length + 1;
      const c = tree.walk();
      for (;;) {
        const inside = c.startPosition.row <= row && c.endPosition.row >= row;
        if (
          inside &&
          identTypes.has(c.nodeType) &&
          c.startPosition.row === row &&
          c.nodeText === name
        )
          return c.startIndex - lineStart;
        if (inside && c.gotoFirstChild()) continue;
        while (!c.gotoNextSibling()) if (!c.gotoParent()) return undefined;
      }
    } finally {
      tree.delete();
    }
  }

  private push<T>(m: Map<string, T[]>, key: string, v: T) {
    const a = m.get(key);
    if (a) a.push(v);
    else m.set(key, [v]);
  }

  private type(fam: Family, key: string, name: string): TypeInfo {
    const k = `${fam}\0${key}`;
    let t = this.types.get(k);
    if (!t) {
      t = { name, methods: new Map(), implements: new Set() };
      this.types.set(k, t);
    }
    return t;
  }

  private add(path: string, fam: Family, root: Node) {
    const pkg = posix.dirname(path);
    const fns: FnRange[] = [];
    const stack: { end: number; name: string }[] = [];
    const c = root.walk();
    const line = (n: Node) => n.startPosition.row + 1;
    const visit = () => {
      const type = c.nodeType;
      while (stack.length && c.startIndex >= stack[stack.length - 1]!.end)
        stack.pop();
      const fn = stack[stack.length - 1]?.name;
      if (identTypes.has(type)) {
        this.push(this.refs, `${fam}\0${c.nodeText}`, {
          path,
          line: c.startPosition.row + 1,
          fn,
        });
        return;
      }
      const decl = declTypes[fam][type];
      const callee = callTypes[fam][type];
      const isFn = fnTypes[fam].has(type);
      const isType =
        classTypes.has(type) || (fam === "go" && type === "type_spec");
      if (!decl && !callee && !isFn && !isType) return;
      const n = c.currentNode;
      if (decl) {
        for (const nm of n.childrenForFieldName("name")) {
          if (!nm || !identTypes.has(nm.type)) continue;
          this.push(this.decls, `${fam}\0${nm.text}`, {
            name: nm.text,
            kind: decl,
            loc: { path, line: line(nm), fn },
          });
        }
      }
      if (callee) {
        const target = n.childForFieldName(callee);
        const name = target ? lastName(target.text) : undefined;
        if (target && name)
          this.push(this.calls, `${fam}\0${name}`, {
            path,
            line: target.endPosition.row + 1,
            fn,
          });
      }
      if (isFn) {
        const name = fnName(n, fam);
        if (name) {
          stack.push({ end: n.endIndex, name });
          fns.push({ start: line(n), end: n.endPosition.row + 1, name });
        }
        if (fam === "go" && type === "method_declaration") {
          const recv = goReceiver(n);
          const m = n.childForFieldName("name");
          if (recv && m)
            this.type(fam, `${pkg}/${recv}`, recv).methods.set(m.text, {
              path,
              line: line(m),
            });
        }
      }
      if (isType) this.addType(path, pkg, fam, n);
    };
    for (;;) {
      visit();
      if (c.gotoFirstChild()) continue;
      let up = false;
      while (!c.gotoNextSibling()) {
        if (!c.gotoParent()) {
          up = true;
          break;
        }
      }
      if (up) break;
    }
    c.delete();
    if (fns.length) this.fns.set(path, fns);
  }

  private addType(path: string, pkg: string, fam: Family, n: Node) {
    const nameNode = n.childForFieldName("name");
    if (!nameNode) return;
    const name = nameNode.text;
    const loc = { path, line: nameNode.startPosition.row + 1 };
    const members = (body: Node | null, kinds: string[]) =>
      (body?.namedChildren ?? [])
        .filter((m): m is Node => !!m && kinds.includes(m.type))
        .map((m) => m.childForFieldName("name"))
        .filter((m): m is Node => !!m);
    if (fam === "go") {
      const t = n.childForFieldName("type");
      if (t?.type === "interface_type")
        this.push(this.ifaces, `${fam}\0${name}`, {
          name,
          loc,
          methods: members(t, ["method_elem", "method_spec"]).map(
            (m) => m.text,
          ),
        });
      else this.type(fam, `${pkg}/${name}`, name).loc = loc;
      return;
    }
    const body = n.childForFieldName("body");
    if (n.type === "interface_declaration") {
      this.push(this.ifaces, `${fam}\0${name}`, {
        name,
        loc,
        methods: members(body, [
          "method_signature",
          "property_signature",
          "method_declaration",
          "property_declaration",
        ]).map((m) => m.text),
      });
      return;
    }
    const t = this.type(fam, `${path}#${name}`, name);
    t.loc = loc;
    for (const m of members(body, [
      "method_definition",
      "public_field_definition",
      "field_definition",
      "method_declaration",
      "property_declaration",
    ]))
      t.methods.set(m.text, { path, line: m.startPosition.row + 1 });
    // implements in TypeScript, the base list in C#.
    for (const ch of n.namedChildren) {
      if (!ch) continue;
      const list =
        ch.type === "class_heritage"
          ? ch.namedChildren.filter((x) => x?.type === "implements_clause")
          : ch.type === "base_list"
            ? [ch]
            : [];
      for (const l of list)
        for (const b of l?.namedChildren ?? []) {
          const bn = b ? lastName(b.text) : undefined;
          if (bn) t.implements.add(bn);
        }
    }
  }

  definition(name: string, fam: Family): Loc[] {
    return (this.decls.get(`${fam}\0${name}`) ?? []).map((d) => d.loc);
  }

  references(name: string, fam: Family): Loc[] {
    return this.refs.get(`${fam}\0${name}`) ?? [];
  }

  callers(name: string, fam: Family): Loc[] {
    return this.calls.get(`${fam}\0${name}`) ?? [];
  }

  /**
   * implementations lists the types that declare every method of the named
   * interface, or name it in an implements or base list. For a method of an
   * interface, it lists that method of those types.
   */
  implementations(name: string, fam: Family): Loc[] {
    const implementers = (i: IfaceInfo) =>
      [...this.types.entries()]
        .filter(([k]) => k.startsWith(`${fam}\0`))
        .map(([, t]) => t)
        .filter(
          (t) =>
            t.implements.has(i.name) ||
            (i.methods.length > 0 && i.methods.every((m) => t.methods.has(m))),
        );
    const direct = this.ifaces.get(`${fam}\0${name}`);
    if (direct)
      return direct.flatMap((i) =>
        implementers(i)
          .map((t) => t.loc ?? [...t.methods.values()][0])
          .filter((l): l is Loc => !!l),
      );
    const out: Loc[] = [];
    for (const [k, list] of this.ifaces) {
      if (!k.startsWith(`${fam}\0`)) continue;
      for (const i of list)
        if (i.methods.includes(name))
          for (const t of implementers(i)) {
            const m = t.methods.get(name);
            if (m) out.push(m);
          }
    }
    return out;
  }

  /** enclosing names the innermost function around a line. */
  enclosing(path: string, line: number): string | undefined {
    let best: FnRange | undefined;
    for (const f of this.fns.get(path) ?? [])
      if (
        f.start <= line &&
        line <= f.end &&
        (!best || f.end - f.start <= best.end - best.start)
      )
        best = f;
    return best?.name;
  }
}
