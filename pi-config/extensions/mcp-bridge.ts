import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";
import fs from "node:fs";
import path from "node:path";

interface MCPToolContent {
  type: string;
  text?: string;
  data?: string;
  mimeType?: string;
}

interface JSONRPCResponse {
  result?: {
    tools?: Array<{
      name: string;
      description?: string;
      inputSchema?: unknown;
    }>;
    content?: MCPToolContent[];
    structuredContent?: unknown;
    isError?: boolean;
  };
  error?: {
    code?: number;
    message?: string;
    data?: unknown;
  };
}

function proxyConfig() {
  const baseUrl = (process.env.PI_PROXY_URL || "").replace(/\/+$/, "");
  const token = process.env.STRATA_PROXY_TOKEN || "";
  if (!baseUrl) {
    throw new Error("PI_PROXY_URL is not set in this sandbox.");
  }
  return { baseUrl, token };
}

function authHeaders(token: string): Record<string, string> {
  const headers: Record<string, string> = {
    "Content-Type": "application/json",
    Accept: "application/json",
  };
  if (token) {
    headers.Authorization = `Bearer ${token}`;
  }
  return headers;
}

let rpcSeq = 1;

async function postMCP(server: string, method: string, params: Record<string, unknown>, signal?: AbortSignal): Promise<JSONRPCResponse> {
  const { baseUrl, token } = proxyConfig();
  const safeName = encodeURIComponent(server.trim());
  const res = await fetch(`${baseUrl}/mcp/${safeName}`, {
    method: "POST",
    headers: authHeaders(token),
    body: JSON.stringify({
      jsonrpc: "2.0",
      id: rpcSeq++,
      method,
      params,
    }),
    signal,
  });
  const text = await res.text();
  if (!res.ok) {
    throw new Error(`Host MCP proxy HTTP ${res.status}: ${text.slice(0, 1000)}`);
  }
  try {
    return JSON.parse(text) as JSONRPCResponse;
  } catch {
    throw new Error(`Invalid JSON from MCP server '${server}': ${text.slice(0, 500)}`);
  }
}

export default function (pi: ExtensionAPI) {
  pi.registerTool({
    name: "mcp_list_servers",
    label: "MCP List Servers",
    description:
      "List enabled host-side MCP servers exposed to this sandbox (e.g. device-broker for USB ESP32 hardware, esp32s3-hw for hardware docs).",
    parameters: Type.Object({}),
    async execute(_toolCallId, _params, signal) {
      try {
        const { baseUrl, token } = proxyConfig();
        const res = await fetch(`${baseUrl}/mcp`, {
          method: "GET",
          headers: authHeaders(token),
          signal,
        });
        const text = await res.text();
        if (!res.ok) {
          return {
            content: [{ type: "text", text: `Failed to list MCP servers (HTTP ${res.status}): ${text}` }],
            details: { ok: false, status: res.status },
          };
        }
        return {
          content: [{ type: "text", text }],
          details: { ok: true },
        };
      } catch (err) {
        return {
          content: [{ type: "text", text: `mcp_list_servers error: ${err instanceof Error ? err.message : String(err)}` }],
          details: { ok: false },
        };
      }
    },
  });

  pi.registerTool({
    name: "mcp_list_tools",
    label: "MCP List Tools",
    description: "Fetch the live tool catalog (names, descriptions, inputSchema) from an enabled host MCP server.",
    parameters: Type.Object({
      server: Type.String({ description: "MCP server name from mcp_list_servers (e.g. 'device-broker')." }),
    }),
    async execute(_toolCallId, params, signal) {
      try {
        const resp = await postMCP(params.server, "tools/list", {}, signal);
        if (resp.error) {
          return {
            content: [{ type: "text", text: `MCP error (${resp.error.code ?? "?"}): ${resp.error.message ?? "unknown"}` }],
            details: { ok: false, error: resp.error },
          };
        }
        const tools = resp.result?.tools || [];
        return {
          content: [{ type: "text", text: JSON.stringify(tools, null, 2) }],
          details: { ok: true, count: tools.length },
        };
      } catch (err) {
        return {
          content: [{ type: "text", text: `mcp_list_tools error: ${err instanceof Error ? err.message : String(err)}` }],
          details: { ok: false },
        };
      }
    },
  });

  pi.registerTool({
    name: "mcp_call",
    label: "MCP Call Tool",
    description:
      "Call a tool on an enabled host MCP server via pi-proxy (for example, calling device-broker tools to inspect/control a physical USB ESP32 device).",
    parameters: Type.Object({
      server: Type.String({ description: "MCP server name (e.g. 'device-broker')." }),
      tool: Type.String({ description: "Tool name from mcp_list_tools (e.g. 'status', 'session', 'submit', 'execute', 'flash', 'cancel')." }),
      arguments: Type.Optional(
        Type.Record(Type.String(), Type.Any(), {
          description: "JSON arguments object matching the tool's inputSchema.",
        }),
      ),
    }),
    async execute(_toolCallId, params, signal) {
      try {
        const resp = await postMCP(
          params.server,
          "tools/call",
          {
            name: params.tool,
            arguments: params.arguments || {},
          },
          signal,
        );
        if (resp.error) {
          return {
            content: [{ type: "text", text: `MCP RPC error (${resp.error.code ?? "?"}): ${resp.error.message ?? "unknown"}` }],
            details: { ok: false, error: resp.error },
          };
        }

        const result = resp.result || {};
        const outContent: Array<{ type: "text"; text: string } | { type: "image"; data: string; mimeType: string }> = [];
        const rawItems = Array.isArray(result.content) ? result.content : [];

        for (let i = 0; i < rawItems.length; i++) {
          const item = rawItems[i];
          if (item.type === "text" && typeof item.text === "string") {
            outContent.push({ type: "text", text: item.text });
          } else if (item.type === "image" && typeof item.data === "string" && typeof item.mimeType === "string") {
            const ext = item.mimeType.includes("png") ? "png" : item.mimeType.includes("jpeg") ? "jpg" : "bin";
            const savedPath = path.join("/tmp", `mcp-${params.server}-${params.tool}-${Date.now()}-${i}.${ext}`);
            try {
              fs.writeFileSync(savedPath, Buffer.from(item.data, "base64"));
              outContent.push({ type: "text", text: `[MCP image saved to ${savedPath} (${item.mimeType})]` });
            } catch {
              // ignore save error
            }
            outContent.push({ type: "image", data: item.data, mimeType: item.mimeType });
          } else {
            outContent.push({ type: "text", text: JSON.stringify(item) });
          }
        }

        if (result.structuredContent !== undefined) {
          outContent.push({ type: "text", text: JSON.stringify(result.structuredContent, null, 2) });
        }

        if (outContent.length === 0) {
          outContent.push({ type: "text", text: JSON.stringify(result) });
        }

        return {
          content: outContent,
          details: { ok: !result.isError, isError: Boolean(result.isError) },
        };
      } catch (err) {
        return {
          content: [{ type: "text", text: `mcp_call error: ${err instanceof Error ? err.message : String(err)}` }],
          details: { ok: false },
        };
      }
    },
  });
}
