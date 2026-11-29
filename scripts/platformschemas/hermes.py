"""Source-only Hermes extractor. Input files are supplied by the Go custodian.

No platform module is imported. Only parameter expressions and named pure
producers are evaluated; unresolved source dependencies fail the extraction.
"""
import ast
import builtins
import copy
import json
import logging
import re
import sys
import typing
import urllib.parse
import __future__

request = json.load(sys.stdin)
files = request["files"]
used = set()


def deny_io(event, args):
    if event == "open" or event.startswith(("socket.", "subprocess.", "ctypes.", "os.exec", "os.spawn")) or event in ("os.system", "os.chdir", "os.mkdir", "os.remove", "os.rename"):
        raise RuntimeError("platformschemas_io_denied")


sys.addaudithook(deny_io)
pure = {"_p", "_op_schema", "_model", "_build_tasks_param_description",
        "build_execute_code_schema", "_build_dynamic_image_schema",
        "_output_path_description", "_script_description", "_bridge_schema",
        "_search_description", "bridge_tool_schemas"}
safe_builtins = {k: getattr(builtins, k) for k in (
    "str", "int", "float", "bool", "dict", "list", "tuple", "set", "frozenset",
    "len", "sorted", "min", "max", "range", "enumerate", "zip", "isinstance",
    "Exception", "ValueError", "TypeError", "any", "all", "sum")}
environments = {}


class Environment(dict):
    def __init__(self, path):
        self.path = path
        used.add(path)
        self.tree = ast.parse(files[path], filename=path)
        self.assignments, self.functions, self.imports = {}, {}, {}
        super().__init__({"__builtins__": safe_builtins})
        for node in self.tree.body:
            if isinstance(node, ast.Assign):
                for target in node.targets:
                    if isinstance(target, ast.Name):
                        self.assignments[target.id] = node.value
            elif isinstance(node, ast.AnnAssign) and isinstance(node.target, ast.Name):
                self.assignments[node.target.id] = node.value
            elif isinstance(node, ast.FunctionDef):
                self.functions[node.name] = node
            elif isinstance(node, ast.ImportFrom) and node.module:
                for alias in node.names:
                    self.imports[alias.asname or alias.name] = (node.module.replace(".", "/") + ".py", alias.name)
        # Explicit public source defaults from the frozen archive recipe.
        self.update(FOREGROUND_MAX_TIMEOUT=600, DEFAULT_READ_LIMIT=2000,
                    _DEFAULT_MAX_CONCURRENT_CHILDREN=10,
                    _get_max_concurrent_children=lambda: 10,
                    _active_image_capabilities=lambda: {
                        "modalities": ["text", "image"], "max_reference_images": 9,
                        "supports_upscale": True, "creative_controls": []})

    def __missing__(self, name):
        if name in safe_builtins:
            return safe_builtins[name]
        if name in self.assignments:
            value = self.expression(self.assignments[name])
        elif name in self.functions and name in pure:
            node = copy.deepcopy(self.functions[name])
            node.decorator_list = []
            if any(isinstance(n, (ast.Import, ast.ImportFrom, ast.Global, ast.Nonlocal)) for n in ast.walk(node)):
                raise RuntimeError("platformschemas_impure_producer")
            exec(compile(ast.Module(body=[node], type_ignores=[]), self.path, "exec",
                         flags=__future__.annotations.compiler_flag), self)
            return self[name]
        elif name in self.imports and self.imports[name][0] in files:
            path, original = self.imports[name]
            value = environment(path)[original]
        else:
            raise NameError(name + " in " + self.path)
        self[name] = value
        return value

    def expression(self, node):
        return eval(compile(ast.Expression(node), self.path, "eval"), self)


def environment(path):
    if path not in environments:
        environments[path] = Environment(path)
    return environments[path]


names = [n for n in environment("toolsets.py")["_HERMES_CORE_TOOLS"] if not n.startswith("kanban_")]
if len(names) != len(set(names)):
    raise RuntimeError("platformschemas_duplicate_tool")
definitions = {}
for path, source in sorted(files.items()):
    if not path.startswith("tools/") or not path.endswith(".py"):
        continue
    if not any(re.search(r"['\"]" + re.escape(name) + r"['\"]", source) for name in names):
        continue
    tree = ast.parse(source, filename=path)
    for node in ast.walk(tree):
        if not isinstance(node, ast.Dict):
            continue
        fields = {k.value: v for k, v in zip(node.keys, node.values) if isinstance(k, ast.Constant) and isinstance(k.value, str)}
        name_node = fields.get("name")
        if isinstance(name_node, ast.Constant) and name_node.value in names and "parameters" in fields:
            name = name_node.value
            # execute_code's dictionary is inside its pure producer.
            if name == "execute_code":
                continue
            if name in definitions:
                raise RuntimeError("platformschemas_duplicate_definition")
            definitions[name] = (path, fields["parameters"])

records = []
for name in names:
    if name == "execute_code":
        path = "tools/code_execution_tool.py"
        env = environment(path)
        params = env["build_execute_code_schema"](env["SANDBOX_ALLOWED_TOOLS"], mode="local")["parameters"]
    else:
        path, expression = definitions[name]
        env = environment(path)
        params = env.expression(expression)
    if name == "image_generate":
        catalog = environment("tools/image_generation_catalog.py")
        model = catalog["FAL_MODELS"][env["DEFAULT_MODEL"]]
        if model["max_reference_images"] != 9:
            raise RuntimeError("platformschemas_default_changed")
        params = env["_build_dynamic_image_schema"]()["parameters"]
    elif name == "delegate_task":
        params["properties"]["tasks"]["items"]["properties"].pop("group", None)
        params["properties"]["tasks"]["description"] = env["_build_tasks_param_description"]()
    records.append({"kind": "builtin", "name": name, "source": path, "parameters": params})

bridge = environment("tools/tool_search.py")["bridge_tool_schemas"](len(names))
for tool in bridge:
    f = tool["function"]
    records.append({"kind": "bridge", "name": f["name"],
                    "source": "tools/tool_search.py::bridge_tool_schemas(37)", "parameters": f["parameters"]})

# This exact standalone source module imports only standard library modules.
used.add("tools/schema_sanitizer.py")
namespace = {"__name__": "schema_archive_sanitizer"}
allowed_modules = {"copy": copy, "logging": logging, "re": re, "typing": typing,
                   "urllib.parse": urllib.parse, "__future__": __future__}


def standard_import(name, globals=None, locals=None, fromlist=(), level=0):
    if level or name not in allowed_modules:
        raise RuntimeError("platformschemas_import_denied")
    return allowed_modules[name]


namespace["__builtins__"] = dict(vars(builtins), __import__=standard_import)
exec(compile(files["tools/schema_sanitizer.py"], "tools/schema_sanitizer.py", "exec"), namespace)
for record in records:
    tool = {"type": "function", "function": {"name": record["name"], "parameters": record["parameters"]}}
    record["parameters"] = namespace["sanitize_tool_schemas"]([tool])[0]["function"]["parameters"]
json.dump({"schemas": records, "used": sorted(used)}, sys.stdout, ensure_ascii=False)
