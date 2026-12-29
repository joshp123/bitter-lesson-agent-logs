# Several machines

> [!NOTE]
> This example documents the stable **v0.1 Go shipper and projector (`main`)**. For the composable Blood `v0.0.25` archive primitives on `blood-primitives`, see [DESIGN.md](../../DESIGN.md) and [docs/blood-primitives.md](../blood-primitives.md).

Each machine ships its raw logs to one place. One Linux host turns them into text, and agents on every machine search that host over ssh. The raw logs can live on the Linux host's own disk or on a NAS share it mounts; this example uses a NAS.

```text
laptop-1, laptop-2   ship over ssh to   nas:/exports/raw-logs/<machine>/
log-host             mounts the share at /mnt/raw-logs, ships its own logs there,
                     and writes the text to /var/lib/bitter-lesson-agent-logs
every machine        ssh log-host "rg ... /var/lib/bitter-lesson-agent-logs/conversation"
```

## The laptops

They only ship, so they never build the Go program.

```nix
{
  imports = [ inputs.bitter-lesson-agent-logs.darwinModules.default ];

  services.bitter-lesson-agent-logs.shipper = {
    enable = true;
    destination = "you@nas.example:/exports/raw-logs";
    t3.enable = true; # only if you use T3 Code
  };
}
```

The user needs an ssh key that works without a prompt: `ssh -o BatchMode=yes you@nas.example true`. Without Nix, install `bitter-lesson-agent-logs-ship` and schedule it with `BITTER_LESSON_AGENT_LOGS_DEST=you@nas.example:/exports/raw-logs`.

## The Linux host

```nix
{
  imports = [ inputs.bitter-lesson-agent-logs.nixosModules.default ];

  fileSystems."/mnt/raw-logs" = {
    device = "nas.example:/exports/raw-logs";
    fsType = "nfs";
    options = [ "nfsvers=4" "_netdev" "nofail" "x-systemd.automount" ];
  };

  services.bitter-lesson-agent-logs = {
    shipper = {
      enable = true;
      user = "user";
      destination = "/mnt/raw-logs";
      sandboxToMachineDir = true; # may write only to /mnt/raw-logs/<this host>
      requiresMountsFor = [ "/mnt/raw-logs" ];
    };
    projection = {
      enable = true;
      user = "user";
      rawDir = "/mnt/raw-logs";
      requiresMountsFor = [ "/mnt/raw-logs" ];
    };
  };
}
```

Create `/exports/raw-logs/<this host>` on the share first, owned by that user: with `sandboxToMachineDir` the shipper cannot create it. The projection reads the share read-only and writes only its own folder. To rebuild every file after changing a setting: `sudo systemctl start --no-block bitter-lesson-agent-logs-reproject`.

## The skill

Render it with the host and paths filled in, and link the result into each machine's skills folders:

```nix
inputs.bitter-lesson-agent-logs.lib.mkSkill {
  inherit pkgs;
  projectionDir = "/var/lib/bitter-lesson-agent-logs";
  searchHost = "log-host";
  rawDir = "/mnt/raw-logs";
}
```
