import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { Check, ChevronsUpDown } from "lucide-react";

import { StatusChip } from "@/components/shared/StatusChip";
import { Button } from "@/components/ui/button";
import {
  Command,
  CommandGroup,
  CommandInput,
  CommandItem,
  CommandList,
} from "@/components/ui/command";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import type { Schemas } from "@/lib/api/client";
import { countLabel, shortId } from "@/lib/format";
import { workloadLiveContainersQueryOptions } from "@/lib/queries/containers";
import { cn } from "@/lib/utils";

const SHOWN = 50;

export function ContainerPicker({
  workspace,
  workload,
  selected,
}: {
  workspace: string;
  workload: Schemas["Workload"];
  selected?: string;
}) {
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState("");
  const navigate = useNavigate();
  const containers = useQuery({
    ...workloadLiveContainersQueryOptions(workspace, workload.id),
    enabled: open,
  });
  const needle = search.trim().toLowerCase();
  const matching = (containers.data ?? []).filter(({ id }) => id.includes(needle));
  const params = { workspace, app: workload.app, kind: workload.kind, name: workload.name };

  const show = (containerId: string | null) => {
    setOpen(false);
    setSearch("");
    void (containerId
      ? navigate({
          to: "/w/$workspace/apps/$app/workloads/$kind/$name/instances/$containerId",
          params: { ...params, containerId },
          search: true,
        })
      : navigate({
          to: "/w/$workspace/apps/$app/workloads/$kind/$name",
          params,
          search: true,
        }));
  };

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button variant="outline" size="sm" aria-label="Choose a container">
          {selected ? <span className="font-mono">{shortId(selected)}</span> : "All containers"}
          <ChevronsUpDown className="size-3 text-muted-foreground" />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="end" className="w-80 max-w-[calc(100vw-2rem)]">
        <Command shouldFilter={false} label="Containers">
          <CommandInput
            value={search}
            onValueChange={setSearch}
            placeholder="Search by container id"
          />
          <CommandList>
            <CommandGroup>
              {needle ? null : (
                <CommandItem value="all" onSelect={() => show(null)}>
                  <Selected on={!selected} />
                  All containers
                </CommandItem>
              )}
              {matching.slice(0, SHOWN).map((container) => (
                <CommandItem
                  key={container.id}
                  value={container.id}
                  title={container.id}
                  onSelect={() => show(container.id)}
                >
                  <Selected on={container.id === selected} />
                  <span className="font-mono text-xs">{shortId(container.id)}</span>
                  <span className="ml-auto">
                    <StatusChip status={container.state} live={container.state === "ready"} />
                  </span>
                </CommandItem>
              ))}
            </CommandGroup>
            <p className="px-3 pb-2 text-2xs text-muted-foreground" role="status">
              {containers.isPending
                ? "Loading containers"
                : containers.isError
                  ? containers.error.message
                  : matching.length > SHOWN
                    ? `First ${SHOWN} of ${countLabel(matching.length, "container")}`
                    : matching.length === 0
                      ? needle
                        ? "No running container matches"
                        : "No containers are running"
                      : countLabel(matching.length, "container")}
            </p>
          </CommandList>
        </Command>
      </PopoverContent>
    </Popover>
  );
}

function Selected({ on }: { on: boolean }) {
  return <Check className={cn("size-3.5", on ? "text-brand" : "invisible")} aria-hidden="true" />;
}
