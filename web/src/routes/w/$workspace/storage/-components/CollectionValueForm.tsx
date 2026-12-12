import { useState } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";

import { ActionError } from "@/components/shared/ActionError";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Textarea } from "@/components/ui/textarea";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { ApiError, type Schemas } from "@/lib/api/client";
import { exactTime } from "@/lib/format";
import { base64ToBytes } from "@/lib/files";
import {
  mapValueQueryOptions,
  parseCollectionJson,
  putQueueMessage,
  refreshCollection,
  setMapValue,
  type CollectionKind,
} from "@/lib/queries/collections";
import { asError } from "@/lib/utils";

export function editableJson(entry: Schemas["MapEntry"]): string | null {
  try {
    const text = new TextDecoder("utf-8", { fatal: true }).decode(base64ToBytes(entry.value));
    return JSON.stringify(JSON.parse(parseCollectionJson(text)), null, 2);
  } catch {
    return null;
  }
}

export function CollectionValueForm({
  workspace,
  kind,
  name: fixedName,
  entry,
  onDone,
  onCancel,
  onReload,
}: {
  workspace: string;
  kind: CollectionKind;
  name?: string;
  entry?: Schemas["MapEntry"];
  onDone: (name: string, key: string) => void;
  onCancel: () => void;
  onReload?: (entry: Schemas["MapEntry"]) => void;
}) {
  const client = useQueryClient();
  const [name, setName] = useState(fixedName ?? "");
  const [key, setKey] = useState(entry?.key ?? "");
  const [json, setJson] = useState(entry ? (editableJson(entry) ?? "") : "");
  const [expiry, setExpiry] = useState(entry ? "keep" : "custom");
  const [seconds, setSeconds] = useState("604800");
  const [validation, setValidation] = useState<string | null>(null);
  const save = useMutation({
    mutationFn: async () => {
      if (kind === "queues") await putQueueMessage(workspace, name.trim(), json);
      else
        await setMapValue(
          workspace,
          name.trim(),
          key,
          json,
          expiry === "keep" ? null : expiry === "never" ? 0 : Number(seconds),
          entry?.revision,
        );
    },
    onSuccess: async () => {
      await refreshCollection(client, workspace, kind, name.trim());
      onDone(name.trim(), key);
    },
  });
  const reload = useMutation({
    mutationFn: async () => {
      const value = await client.fetchQuery({
        ...mapValueQueryOptions(workspace, name, key),
        staleTime: 0,
      });
      if (value === null) throw new Error("This key is gone. It was deleted or it expired.");
      onReload?.(value);
    },
  });
  const busy = save.isPending || reload.isPending;
  const conflict = save.error instanceof ApiError && save.error.status === 409;

  return (
    <form
      className="grid gap-3 rounded-md border border-border bg-muted/20 p-4"
      onSubmit={(event) => {
        event.preventDefault();
        try {
          parseCollectionJson(json);
          setValidation(null);
          save.mutate();
        } catch (error) {
          setValidation(asError(error, "Enter valid JSON.").message);
        }
      }}
    >
      <fieldset disabled={busy} className="grid min-w-0 gap-3">
        {!fixedName ? (
          <label className="grid gap-1.5 text-xs">
            {kind === "maps" ? "Map name" : "Queue name"}
            <Input
              autoFocus
              required
              value={name}
              onChange={(event) => setName(event.target.value)}
              className="font-mono"
            />
          </label>
        ) : null}
        {kind === "maps" ? (
          <label className="grid gap-1.5 text-xs">
            Key
            <Input
              required
              value={key}
              disabled={entry !== undefined}
              onChange={(event) => setKey(event.target.value)}
              className="font-mono"
            />
          </label>
        ) : null}
        <label className="grid min-w-0 gap-1.5 text-xs">
          {kind === "maps" ? "Value (JSON)" : "Message (JSON)"}
          <Textarea
            required
            rows={7}
            value={json}
            onChange={(event) => setJson(event.target.value)}
            spellCheck={false}
            placeholder={'{"status": "ready"}'}
            className="font-mono p-3 text-xs"
          />
        </label>
        {kind === "maps" ? (
          <div className="flex flex-wrap items-end gap-3">
            <label className="grid gap-1.5 text-xs">
              Expiry
              <Select value={expiry} onValueChange={setExpiry}>
                <SelectTrigger aria-label="Expiry">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {entry ? <SelectItem value="keep">Keep existing expiry</SelectItem> : null}
                  <SelectItem value="custom">Expire after</SelectItem>
                  <SelectItem value="never">No expiry</SelectItem>
                </SelectContent>
              </Select>
            </label>
            {expiry === "custom" ? (
              <label className="grid gap-1.5 text-xs">
                Seconds, up to 7 days
                <Input
                  type="number"
                  min={1}
                  max={604800}
                  step={1}
                  required
                  value={seconds}
                  onChange={(event) => setSeconds(event.target.value)}
                  className="w-40"
                />
              </label>
            ) : null}
          </div>
        ) : null}
        {entry ? (
          <p className="text-xs text-muted-foreground">
            Current expiry: {entry.expires_at ? exactTime(entry.expires_at) : "No expiry"}
          </p>
        ) : null}
        <div className="flex flex-wrap items-center gap-2">
          <Button
            pending={save.isPending}
            type="submit"
            size="sm"
            disabled={!name.trim() || !json.trim() || (kind === "maps" && !key)}
          >
            {entry ? "Save value" : kind === "maps" ? "Add key" : "Add message"}
          </Button>
          <Button type="button" variant="ghost" size="sm" onClick={onCancel}>
            Cancel
          </Button>
        </div>
      </fieldset>
      <ActionError error={validation ?? save.error} />
      {conflict && entry ? (
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={busy}
          onClick={() => reload.mutate()}
        >
          Discard draft and reload
        </Button>
      ) : null}
      <ActionError error={reload.error} />
    </form>
  );
}
