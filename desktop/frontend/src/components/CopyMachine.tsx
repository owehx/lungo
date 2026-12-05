import { useState } from "react";
import { createPortal } from "react-dom";
import { CopyPlus } from "lucide-react";
import { call, errText } from "../lib/api";
import { openShellTab, runOp, useStore } from "../lib/store";
import { Button, Field, Input, Modal, ModalHeader, Spinner } from "./ui";
import { OpLog } from "./OpLog";

interface CopyPlanView {
  text: string;
  problems: string[] | null;
  commands: string[] | null;
}

const NAME = /^[a-z]([a-z0-9-]{0,40}[a-z0-9])?$/;

/**
 * Copy a cloud machine into a new one. The plan (disks, method, time, cost, what is made safe)
 * is shown first; nothing is created until the person presses "Copy machine".
 */
export function CopyMachineDialog({ from, onClose }: { from: string; onClose: () => void }) {
  const taken = useStore((s) => s.machines.map((m) => m.machine.name));
  const [name, setName] = useState(() => {
    for (let i = 2; ; i++) if (!taken.includes(`${from}-${i}`)) return `${from}-${i}`;
  });
  const [zone, setZone] = useState("");
  const [size, setSize] = useState("");
  const [plan, setPlan] = useState<CopyPlanView | null>(null);
  const [planning, setPlanning] = useState(false);
  const [error, setError] = useState("");
  const [op, setOp] = useState<string | null>(null);
  const opState = useStore((s) => (op ? s.ops[op] : undefined));
  const nameOk = NAME.test(name) && !taken.includes(name);

  const showPlan = async () => {
    setPlanning(true);
    setError("");
    try {
      setPlan(await call<CopyPlanView>("CopyMachinePlan", from, name, zone.trim(), size.trim()));
    } catch (e) {
      setError(errText(e));
    } finally {
      setPlanning(false);
    }
  };
  const copy = async () => setOp(await runOp(call<string>("CopyMachine", from, name, zone.trim(), size.trim()), true));
  const blocked = !!plan?.problems?.length;

  return createPortal(
    <Modal open onClose={onClose} width={720} dismissable={!opState?.info.running}>
      <ModalHeader
        title={`Copy ${from}`}
        subtitle="A new machine with the same disks: its own host keys and Tailscale node, none of its sessions."
        onClose={onClose}
        icon={<CopyPlus size={15} />}
      />
      {op ? (
        <>
          <div className="max-h-[56vh] overflow-y-auto px-5 py-4">
            <OpLog id={op} />
          </div>
          <div className="flex justify-end gap-2 border-t border-line px-5 py-3">
            {opState?.end && !opState.end.error ? (
              <Button
                variant="primary"
                onClick={() => {
                  onClose();
                  openShellTab(name);
                }}
              >
                Open shell
              </Button>
            ) : (
              <Button onClick={onClose}>{opState?.info.running ? "Run in background" : "Close"}</Button>
            )}
          </div>
        </>
      ) : plan ? (
        <>
          <div className="max-h-[56vh] overflow-y-auto px-5 py-4">
            <pre className="font-mono text-[11.5px] leading-[1.5] whitespace-pre-wrap text-fg">{plan.text}</pre>
            {!!plan.commands?.length && (
              <details className="mt-3">
                <summary className="cursor-default text-[12px] text-muted">gcloud steps</summary>
                <pre className="mt-1.5 font-mono text-[11px] leading-[1.5] whitespace-pre-wrap text-subtle">{plan.commands.join("\n")}</pre>
              </details>
            )}
          </div>
          <div className="flex items-center justify-end gap-2 border-t border-line px-5 py-3">
            <span className="mr-auto text-[12px] text-subtle">{blocked ? "Fix the above first." : "Nothing has been created yet."}</span>
            <Button variant="ghost" onClick={() => setPlan(null)}>
              Back
            </Button>
            <Button variant="primary" icon={<CopyPlus size={14} />} disabled={blocked} onClick={copy}>
              Copy machine
            </Button>
          </div>
        </>
      ) : (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            if (nameOk && !planning) showPlan();
          }}
        >
          <div className="flex flex-col gap-4 px-5 py-4">
            <Field label="Name of the copy" hint={nameOk ? "Becomes `ssh <name>`." : "Lowercase letters, digits and dashes, starting with a letter, not taken yet."}>
              <Input mono autoFocus value={name} onChange={(e) => setName(e.target.value.toLowerCase())} />
            </Field>
            <div className="grid grid-cols-2 gap-3">
              <Field label="Zone" hint="Empty: the same zone (fastest, nothing temporary).">
                <Input mono value={zone} onChange={(e) => setZone(e.target.value)} placeholder="same as source" />
              </Field>
              <Field label="Machine type" hint="Empty: the same type.">
                <Input mono value={size} onChange={(e) => setSize(e.target.value)} placeholder="same as source" />
              </Field>
            </div>
            {error && <div className="text-[12.5px] text-bad">{error}</div>}
          </div>
          <div className="flex justify-end gap-2 border-t border-line px-5 py-3">
            <Button variant="ghost" type="button" onClick={onClose}>
              Cancel
            </Button>
            <Button variant="primary" type="submit" disabled={!nameOk || planning}>
              {planning ? <Spinner size={13} /> : "Show plan"}
            </Button>
          </div>
        </form>
      )}
    </Modal>,
    document.body,
  );
}
