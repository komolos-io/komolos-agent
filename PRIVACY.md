# Privacy notice

Version 1. This is about komolos-agent, the program that runs on your machine.

## What we receive

Nothing. komolos-agent has no account, no telemetry, no usage statistics and no crash reporting. It does not send your data, logins, addresses or results to us.

## What it reads

- The cloud and Kubernetes command-line settings on this machine, for names, regions, account IDs and expiry times. Where a file holds a password, token or key, it notes only that one is there.
- The servers, databases and clusters you name: their settings and structure and, during a move, the data you chose to move.

## Where your data goes

During a database move, rows go straight from your source to your destination. They do not pass through us. When you ask it to check a login, it runs that provider's own tool on your machine, and the provider sees the request as it would from you.

## What it keeps, on your machine

- komolos.yaml and the move's report: addresses, user names, your choices, results, and the user and computer name that ran the move. No passwords, tokens or keys.
- For a move between Kubernetes clusters, a folder with the app's settings, so you can see what is copied. It includes the app's Secrets, readable by your user only, unless you leave them out with --include-secrets=false. Delete it when you no longer need it.
- Inventory, check and connection files, if you ask for them.
- A small file that records that you accepted the terms, and when.
- If the screen has a fault, a technical note in your temporary folder.

You can delete any of these at any time. While a copy runs, the source database also holds a note with the run's number and the user and computer name that started it. It is removed at the end.

## If you move personal data

You decide what is moved, where and why. We never have access to it, so the duties to the people it is about stay with you and the providers you choose.

## Downloads

Releases come from GitHub. GitHub handles your download under its own privacy statement.
