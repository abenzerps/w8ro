// Offline source extractor; receives public files from Go, never imports OpenClaw.
import vm from 'node:vm';
import path from 'node:path';
import {TextEncoder, TextDecoder} from 'node:util';
let input = '';
for await (const chunk of process.stdin) input += chunk;
const {files} = JSON.parse(input);
const used = new Set();
const modules = new Map();
const context = vm.createContext({TextEncoder, TextDecoder}, {codeGeneration: {strings: false, wasm: false}});
function typeModule(file) {
  if (modules.has(file)) return modules.get(file);
  if (!file.startsWith('node_modules/typebox/build/') || !files[file]) throw Error('platformschemas_import_denied');
  used.add(file);
  const mod = new vm.SourceTextModule(files[file], {context, identifier: file});
  modules.set(file, mod);
  return mod;
}
const typebox = typeModule('node_modules/typebox/build/index.mjs');
await typebox.link((specifier, parent) => {
  if (!specifier.startsWith('.')) throw Error('platformschemas_import_denied');
  return typeModule(path.posix.normalize(path.posix.join(path.posix.dirname(parent.identifier), specifier)));
});
await typebox.evaluate({timeout: 10000});
const Type = typebox.namespace.Type;
const result = {schemas: [], raw_schemas: [], used: []};
// Rolldown emits top-level declarations at column zero. Reject a changed layout
// rather than importing an entry point or executing module initialization.
function declarationEnd(source, start, functionBody = false) {
  let quote = '', comment = '', depth = 0;
  for (let i = start; i < source.length; i++) {
    const c = source[i], n = source[i + 1];
    if (comment === '//') { if (c === '\n') comment = ''; continue; }
    if (comment === '/*') { if (c === '*' && n === '/') { comment = ''; i++; } continue; }
    if (quote) { if (c === '\\') i++; else if (c === quote) quote = ''; continue; }
    if (c === '/' && (n === '/' || n === '*')) {comment = c + n; i++; continue;}
    if (c === '/' && /[=(:,[!&|?;{]$|\breturn$/.test(source.slice(start, i).trimEnd())) {
      let characterClass = false;
      for (i++; i < source.length; i++) {
        if (source[i] === '\\') {i++; continue;}
        if (source[i] === '[') characterClass = true;
        if (source[i] === ']') characterClass = false;
        if (source[i] === '/' && !characterClass) break;
      }
      continue;
    }
    if ('\'"`'.includes(c)) {quote = c; continue;}
    if ('({['.includes(c)) depth++;
    if (')}]'.includes(c)) depth--;
    if (functionBody && c === '}' && depth === 0) return i + 1;
    if (c === ';' && depth === 0) return i + 1;
  }
  throw Error('platformschemas_source_layout_changed');
}
const sourceModules = new Map();
function sourceModule(file) {
  if (sourceModules.has(file)) return sourceModules.get(file);
  if (!files[file]) throw Error('platformschemas_source_missing:' + file);
  used.add(file);
  const source = files[file], declarations = new Map(), imports = new Map();
  for (const m of source.matchAll(/^function ([\w$]+)\(/gm)) {
    declarations.set(m[1], {start:m.index});
  }
  for (const m of source.matchAll(/^const ([\w$]+)\s*=/gm)) declarations.set(m[1], m.index);
  for (const m of source.matchAll(/^import \{([^}]+)\} from "([^"]+)";/gm)) {
    for (const field of m[1].split(',')) {
      const [exported, local = exported] = field.trim().split(/\s+as\s+/);
      imports.set(local, {exported, specifier: m[2]});
    }
  }
  const sandbox = vm.createContext({Type}, {codeGeneration: {strings: false, wasm: false}});
  const resolving = new Set();
  function evaluate(expression) {
    for (let attempt = 0; attempt < 200; attempt++) {
      try {return new vm.Script(expression, {filename:file}).runInContext(sandbox, {timeout: 10000});}
      catch (e) {
        const missing = /^([\w$]+) is not defined$/.exec(e.message);
        if (!missing) throw e;
        let owner = null;
        for (const line of e.stack.split('\n').slice(1)) {
          for (const [candidate, mod] of sourceModules) if (line.includes(candidate + ':')) {owner = mod; break;}
          if (owner) break;
        }
        (owner?.resolve ?? resolve)(missing[1]);
      }
    }
    throw Error('platformschemas_dependency_limit');
  }
  function resolve(name) {
    if (Object.hasOwn(sandbox, name)) return sandbox[name];
    if (resolving.has(name)) throw Error('platformschemas_dependency_cycle:' + name);
    resolving.add(name);
    try {
      if (declarations.has(name)) {
        let code = declarations.get(name);
        if (typeof code === 'number') code = source.slice(code, declarationEnd(source, code));
        else if (typeof code === 'object') code = source.slice(code.start, declarationEnd(source, code.start, true));
        // var allows a failed pure initializer to be retried after resolving a dependency.
        if (code.startsWith('const ')) code = code.replace(/^const /, 'var ');
        return evaluate(code + '\n' + name);
      }
      const imported = imports.get(name);
      if (!imported || !imported.specifier.startsWith('.')) throw Error('platformschemas_unresolved:' + name + ':' + file);
      const target = path.posix.normalize(path.posix.join(path.posix.dirname(file), imported.specifier));
      const exported = /export \{([^}]+)\};/.exec(files[target] ?? '');
      if (!exported) throw Error('platformschemas_export_missing:' + target);
      for (const field of exported[1].split(',')) {
        const [original, alias = original] = field.trim().split(/\s+as\s+/);
        if (alias === imported.exported) {
          sandbox[name] = sourceModule(target).resolve(original);
          return sandbox[name];
        }
      }
      throw Error('platformschemas_export_missing:' + name);
    } finally {resolving.delete(name);}
  }
  const mod = {resolve, evaluate}; sourceModules.set(file, mod); return mod;
}
function find(fragment, prefix = 'dist/') {
  const matches = Object.keys(files).filter(f => f.startsWith(prefix) && files[f].includes(fragment));
  if (matches.length !== 1) throw Error('platformschemas_source_ambiguous:' + fragment);
  return matches[0];
}
const coding = find('function createOpenClawCodingTools(');
const core = find('function createOpenClawTools(');
const sessions = find('function createCodingTools(');
const shell = find('const execSchema =');
const cron = find('function createCronToolSchema(');
used.add(coding);
const imageStart = files[core].indexOf('function createImageTool(');
const imageBody = files[core].slice(imageStart, declarationEnd(files[core], imageStart, true));
const imageParameters = /parameters: (Type.Object\([\s\S]*?\)),\n\t\texecute:/.exec(imageBody)?.[1];
if (!imageParameters) throw Error('platformschemas_image_schema_missing');
// Source-defined built-in candidates for a regular non-embedded local agent.
// Credential/backend-dependent tools are archived as candidates, never as a
// claim that a particular user's session enables them. No plugins or handlers.
const selection = [
  [sessions, 'read', 'readSchema'], [sessions, 'write', 'writeSchema'], [sessions, 'edit', 'editSchema'],
  [shell, 'exec', 'execSchema'], [shell, 'process', 'processSchema'],
  [core, 'nodes', 'NodesToolSchema'], [cron, 'cron', 'createCronToolSchema()'],
  [core, 'message', 'buildMessageToolSchemaFromActions(["send","broadcast"],{includePresentation:false,includeDeliveryPin:false,includeBestEffort:false})'], [core, 'tts', 'TtsToolSchema'],
  [core, 'gateway', 'GatewayToolSchema'], [core, 'agents_list', 'AgentsListToolSchema'],
  [core, 'get_goal', 'Type.Object({})'], [core, 'create_goal', 'CreateGoalToolSchema'],
  [core, 'update_goal', 'UpdateGoalToolSchema'], [core, 'skill_workshop', 'SkillWorkshopToolSchema'],
  [core, 'update_plan', 'UpdatePlanToolSchema'], [core, 'sessions_list', 'SessionsListToolSchema'],
  [core, 'sessions_history', 'SessionsHistoryToolSchema'], [core, 'sessions_send', 'SessionsSendToolSchema'],
  [core, 'sessions_spawn', 'createSessionsSpawnToolSchema({acpAvailable:false,threadAvailable:false})'],
  [core, 'sessions_yield', 'SessionsYieldToolSchema'], [core, 'subagents', 'SubagentsToolSchema'],
  [core, 'session_status', 'SessionStatusToolSchema'], [core, 'web_search', 'WebSearchSchema'],
  [core, 'web_fetch', 'WebFetchSchema'], [core, 'image_generate', 'ImageGenerateToolSchema'],
  [core, 'music_generate', 'MusicGenerateToolSchema'], [core, 'pdf', 'PdfToolSchema'],
  [core, 'video_generate', 'createVideoGenerateToolSchema({includeAudioReferences:false})'],
  [core, 'image', imageParameters]
];
// Bind the candidate inventory to source assembly, not just a frozen name list.
// A new simple schema producer can be archived automatically. A changed dynamic
// producer fails closed and needs an explicit extraction recipe review.
const assemblyStart = files[core].indexOf('function createOpenClawTools(');
const assembly = files[core].slice(assemblyStart, declarationEnd(files[core], assemblyStart, true));
const excludedFactories = new Set(['createCrestodianTool', 'createHeartbeatResponseTool', 'createTranscriptsTool']);
const dynamicNames = new Set(['message', 'sessions_spawn', 'video_generate', 'image']);
const discovered = new Set();
for (const factory of new Set([...assembly.matchAll(/\b(create[A-Z]\w*Tool)\(/g)].map(m => m[1]))) {
  if (excludedFactories.has(factory)) continue;
  const file = find('function ' + factory + '(');
  const start = files[file].indexOf('function ' + factory + '(');
  const body = files[file].slice(start, declarationEnd(files[file], start, true));
  const name = /\n\t\tname: "([^"]+)"/.exec(body)?.[1];
  if (!name) throw Error('platformschemas_tool_identity_changed');
  discovered.add(name); used.add(file);
  let entry = selection.find(entry => entry[1] === name);
  if (dynamicNames.has(name)) continue;
  const expression = /\n\t\tparameters: ([^\n]+),/.exec(body)?.[1];
  if (!expression) throw Error('platformschemas_dynamic_recipe_required:' + factory);
  if (!entry) {entry = [file, name, expression]; selection.push(entry);}
  else {entry[0] = file; entry[2] = expression;}
}
for (let i = selection.length - 1; i >= 5; i--) if (!discovered.has(selection[i][1])) selection.splice(i, 1);
const normalizerFile = find('function normalizeToolParameterSchema(', 'node_modules/@openclaw/ai/dist/');
const normalizer = sourceModule(normalizerFile);
for (const [file, name, expression] of selection) {
  const mod = sourceModule(file);
  // Resolve the expression's first source identifier, then dependencies on demand.
  const first = /^[\w$]+/.exec(expression)[0];
  if (first !== 'Type') mod.resolve(first);
  const parameters = mod.evaluate('(' + expression + ')');
  const raw = JSON.parse(JSON.stringify(parameters));
  const source = file + '::' + (name === 'image' ? 'createImageTool.parameters' : expression);
  result.raw_schemas.push({kind: 'builtin', name, source, parameters: raw});
  normalizer.resolve('normalizeToolParameterSchema');
  normalizer.evaluate('var archiveInput = ' + JSON.stringify(raw));
  const prepared = normalizer.evaluate('normalizeToolParameterSchema(archiveInput,{modelProvider:"w8ro.com",modelCompat:{toolSchemaProfile:"gemini"}})');
  result.schemas.push({kind: 'builtin', name, source, parameters: JSON.parse(JSON.stringify(prepared))});
}
used.add('node_modules/typebox/package.json'); used.add('node_modules/typebox/license');
used.add('node_modules/@openclaw/ai/package.json');
result.used = [...used].sort();
process.stdout.write(JSON.stringify(result));
