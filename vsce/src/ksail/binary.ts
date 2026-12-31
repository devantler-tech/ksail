/**
 * KSail Binary Execution
 *
 * Provides direct execution of the KSail CLI binary.
 */

import { workingDirectory } from "./project.js";
import { spawn } from "child_process";
import * as vscode from "vscode";

/**
 * Result from running a KSail command
 */
export interface KSailResult {
  stdout: string;
  stderr: string;
  exitCode: number;
}

/**
 * Get the configured KSail binary path
 */
export function getBinaryPath(): string {
  const config = vscode.workspace.getConfiguration("ksail");
  return config.get<string>("binaryPath", "ksail").trim() || "ksail";
}

/**
 * Run a KSail command and return the result
 *
 * @param args Command arguments
 * @param cwd Working directory (defaults to the chosen project folder)
 * @param outputChannel Optional output channel for streaming output
 * @param timeout Limit read-only probes. Never interrupt a cluster change.
 */
export async function runKsailCommand(
  args: string[],
  cwd?: string,
  outputChannel?: vscode.OutputChannel,
  timeout?: number
): Promise<KSailResult> {
  const binaryPath = getBinaryPath();
  const workingDir = cwd ?? workingDirectory();

  if (outputChannel) {
    outputChannel.appendLine(`> ${binaryPath} ${args.join(" ")}`);
  }

  return new Promise((resolve, reject) => {
    const proc = spawn(binaryPath, args, {
      cwd: workingDir,
      timeout,
      killSignal: timeout ? "SIGKILL" : undefined,
      // Lets the usage counts tell the extension from a person who types a command.
      env: { ...process.env, KSAIL_STARTED_BY: "vscode" },
    });

    let stdout = "";
    let stderr = "";

    proc.stdout.on("data", (data: Buffer) => {
      const text = data.toString();
      stdout += text;
      if (outputChannel) {
        outputChannel.append(text);
      }
    });

    proc.stderr.on("data", (data: Buffer) => {
      const text = data.toString();
      stderr += text;
      if (outputChannel) {
        outputChannel.append(text);
      }
    });

    proc.on("error", (error) => {
      reject(new Error(
        `Cannot run "${binaryPath}". Install KSail or check ksail.binaryPath. ${error.message}`
      ));
    });

    proc.on("close", (code, signal) => {
      if (timeout && proc.killed) {
        reject(new Error(`KSail did not respond within ${timeout / 1000} seconds. Check ksail.binaryPath and try again.`));
        return;
      }
      // A command that a signal ended has no exit code, and it did not finish its work.
      resolve({
        stdout,
        stderr: signal ? `${stderr}\nKSail was stopped by ${signal}`.trim() : stderr,
        exitCode: code ?? 1,
      });
    });
  });
}

/**
 * Check if the KSail binary is available
 */
export async function isBinaryAvailable(): Promise<boolean> {
  try {
    const result = await runKsailCommand(["--version"], undefined, undefined, 5_000);
    return result.exitCode === 0 && /^ksail\b/i.test(result.stdout.trim());
  } catch {
    return false;
  }
}

// Activation and the command that triggered it can check the same path together.
let checking: { path: string; result: Thenable<boolean> } | undefined;

/** ensureBinary offers recovery before asking the user for any wizard input. */
export async function ensureBinary(): Promise<boolean> {
  const path = getBinaryPath();
  if (checking?.path === path) {
    return await checking.result && path === getBinaryPath();
  }
  const result = vscode.window.withProgress(
    { location: vscode.ProgressLocation.Window, title: "Checking KSail CLI..." },
    isBinaryAvailable
  );
  checking = { path, result };
  try {
    const available = await result;
    if (path !== getBinaryPath()) {
      return false;
    }
    if (!available) {
      void vscode.window.showWarningMessage(
        `Could not verify the KSail CLI at "${path}". Install KSail or set ksail.binaryPath to its executable, then try again.`,
        "Install KSail", "Open Settings"
      ).then((action) => {
        if (action === "Install KSail") {
          void vscode.env.openExternal(vscode.Uri.parse("https://ksail.devantler.tech/installation/"));
        } else if (action === "Open Settings") {
          void vscode.commands.executeCommand("workbench.action.openSettings", "ksail.binaryPath");
        }
      });
    }
    return available;
  } finally {
    if (checking?.result === result) {
      checking = undefined;
    }
  }
}
