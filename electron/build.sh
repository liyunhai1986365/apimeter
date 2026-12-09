#!/bin/bash

set -e

echo "Building New API Electron App..."

echo "Step 1: Building frontend..."
cd "$(dirname "$0")/.."
export VITE_REACT_APP_VERSION="$(git describe --tags)"
for theme in default classic; do
    (cd "web/$theme" && bun install && DISABLE_ESLINT_PLUGIN=true bun run build)
done

echo "Step 2: Building Go backend..."

if [[ "$OSTYPE" == "darwin"* ]]; then
    echo "Building for macOS..."
    CGO_ENABLED=1 go build -ldflags="-s -w -X 'github.com/QuantumNous/new-api/common.Version=$VITE_REACT_APP_VERSION'" -o new-api
    cd electron
    npm install
    npm run build:mac
elif [[ "$OSTYPE" == "linux-gnu"* ]]; then
    echo "Building for Linux..."
    CGO_ENABLED=1 go build -ldflags="-s -w -X 'github.com/QuantumNous/new-api/common.Version=$VITE_REACT_APP_VERSION'" -o new-api
    cd electron
    npm install
    npm run build:linux
elif [[ "$OSTYPE" == "msys" || "$OSTYPE" == "cygwin" || "$OSTYPE" == "win32" ]]; then
    echo "Building for Windows..."
    CGO_ENABLED=1 go build -ldflags="-s -w -X 'github.com/QuantumNous/new-api/common.Version=$VITE_REACT_APP_VERSION'" -o new-api.exe
    cd electron
    npm install
    npm run build:win
else
    echo "Unknown OS, building for current platform..."
    CGO_ENABLED=1 go build -ldflags="-s -w -X 'github.com/QuantumNous/new-api/common.Version=$VITE_REACT_APP_VERSION'" -o new-api
    cd electron
    npm install
    npm run build
fi

echo "Build complete! Check electron/dist/ for output."