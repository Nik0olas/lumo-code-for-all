#!/bin/sh
set -e

git clone https://github.com/Nik0olas/lumo-code-for-all
cd lumo-code-for-all
go build .

echo "lumo-code-for-all has been installed in this directory. Run './lumo-code-for-all login' to login and then either './lumo-code-for-all serve' to start the server or './lumo-code-for-all autostart' to make this tool start automatically when you start your coding agent"
