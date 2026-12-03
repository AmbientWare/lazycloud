import * as THREE from "three";
import { RoomEnvironment } from "three/addons/environments/RoomEnvironment.js";
import { RoundedBoxGeometry } from "three/addons/geometries/RoundedBoxGeometry.js";
import { scenePalette } from "@/components/canvasui/scenePalette";

import { createDevboxFocus } from "./devboxFocus";
import { REDUCED_MOTION_QUERY } from "@/hooks/use-media-query";
import { watchOnScreen } from "@/lib/on-screen";

const AGENTS = ["codex", "claude-code", "opencode", "pi"];
const ASSEMBLED_COUNT = 27;
const COUNT = ASSEMBLED_COUNT + 36;
const EXPANSION_DURATION = 800;
const ROTATION_SETTLE_DURATION = 1100;
const RECOMBINE_DURATION = 850;
const foregroundRotations = [
  new THREE.Euler(-0.18, 0.5, -0.14),
  new THREE.Euler(0.1, 0.05, 0.16),
  new THREE.Euler(-0.12, 0.85, 0.08),
];

function ease(value: number) {
  const t = THREE.MathUtils.clamp(value, 0, 1);
  return t * t * t * (t * (t * 6 - 15) + 10);
}

function easeOut(value: number) {
  return 1 - (1 - THREE.MathUtils.clamp(value, 0, 1)) ** 3;
}

function spring(seconds: number, damping = 0.68, frequency = 22) {
  const damped = frequency * Math.sqrt(1 - damping * damping);
  return (
    1 -
    Math.exp(-damping * frequency * seconds) *
      (Math.cos(damped * seconds) + ((damping * frequency) / damped) * Math.sin(damped * seconds))
  );
}

async function loadImage(url: string) {
  const image = new Image();
  image.src = url;
  await image.decode();
  return image;
}

export async function createDevboxScene(
  canvas: HTMLCanvasElement,
  stage: HTMLButtonElement,
  onContextLost: () => void,
) {
  const theme = getComputedStyle(stage);
  const brand = new THREE.Color(theme.getPropertyValue("--brand").trim());
  const grainSource = theme.getPropertyValue("--surface-grain").trim();
  const grainUrl = /^url\(["']?(.*?)["']?\)$/.exec(grainSource)?.[1];
  if (!grainUrl) throw new Error("The surface grain texture is unavailable");
  const [agentImages, logoImage, grainImage] = await Promise.all([
    Promise.all(AGENTS.map((agent) => loadImage(`/agents/${agent}.svg`))),
    loadImage("/lazycloud.png"),
    loadImage(grainUrl),
  ]);
  const renderer = new THREE.WebGLRenderer({ canvas, antialias: true, alpha: true });
  renderer.setPixelRatio(Math.min(window.devicePixelRatio, 2));
  renderer.setClearColor(scenePalette.black, 0);
  renderer.toneMapping = THREE.ACESFilmicToneMapping;
  const scene = new THREE.Scene();
  scene.add(new THREE.HemisphereLight(scenePalette.devboxSky, scenePalette.devboxGround, 1.2));
  const key = new THREE.DirectionalLight(scenePalette.devboxKey, 2);
  key.position.set(-3, 7, 4);
  const rim = new THREE.DirectionalLight(brand, 0.8);
  rim.position.set(4, 2, -5);
  scene.add(key, rim);
  const studio = new RoomEnvironment();
  const reflection = new THREE.PMREMGenerator(renderer);
  const environment = reflection.fromScene(studio, 0.04);
  scene.environment = environment.texture;
  scene.environmentIntensity = 0.2;
  studio.dispose();
  reflection.dispose();

  const camera = new THREE.PerspectiveCamera(34, 1, 0.1, 60);
  const focusEffect = createDevboxFocus(renderer, camera);
  const cameraDirection = new THREE.Vector3(6, 5, 12).normalize();
  camera.position.copy(cameraDirection).multiplyScalar(15);
  camera.lookAt(0, 0, 0);
  const right = new THREE.Vector3(1, 0, 0).applyQuaternion(camera.quaternion);
  const up = new THREE.Vector3(0, 1, 0).applyQuaternion(camera.quaternion);
  const textures: THREE.Texture[] = [];
  const materials: THREE.Material[] = [];
  const geometries: THREE.BufferGeometry[] = [];

  const grainBitmap = document.createElement("canvas");
  grainBitmap.width = grainBitmap.height = 360;
  const grainContext = grainBitmap.getContext("2d");
  if (!grainContext) throw new Error("The surface texture canvas is unavailable");
  const face = grainContext.createLinearGradient(0, 0, 360, 360);
  face.addColorStop(0, scenePalette.devboxFace[0]);
  face.addColorStop(0.45, scenePalette.devboxFace[1]);
  face.addColorStop(1, scenePalette.devboxFace[2]);
  grainContext.fillStyle = face;
  grainContext.fillRect(0, 0, 360, 360);
  const highlight = grainContext.createRadialGradient(40, 0, 0, 40, 0, 340);
  const glow = brand.getRGB({ r: 0, g: 0, b: 0 }, THREE.SRGBColorSpace);
  const glowAt = (alpha: number) =>
    `rgb(${glow.r * 255} ${glow.g * 255} ${glow.b * 255} / ${alpha}%)`;
  highlight.addColorStop(0, glowAt(12));
  highlight.addColorStop(0.5, glowAt(3));
  highlight.addColorStop(1, glowAt(0));
  grainContext.fillStyle = highlight;
  grainContext.fillRect(0, 0, 360, 360);
  grainContext.globalAlpha = 0.8;
  grainContext.drawImage(grainImage, 0, 0, 360, 360);
  const grain = new THREE.CanvasTexture(grainBitmap);
  grain.colorSpace = THREE.SRGBColorSpace;
  grain.anisotropy = renderer.capabilities.getMaxAnisotropy();
  textures.push(grain);

  function surface(color: string) {
    const material = new THREE.MeshStandardMaterial({
      color,
      roughness: 0.94,
      metalness: 0.04,
      map: grain,
      emissive: scenePalette.white,
      emissiveMap: grain,
      emissiveIntensity: 0.18,
    });
    materials.push(material);
    return material;
  }
  const bodyMaterial = surface(scenePalette.white);
  const capMaterial = surface(scenePalette.devboxCap);
  const seamMaterial = new THREE.MeshBasicMaterial({ color: scenePalette.devboxSeam });
  materials.push(seamMaterial);
  const bodyGeometry = new RoundedBoxGeometry(0.94, 0.94, 0.94, 4, 0.055);
  const capGeometry = new RoundedBoxGeometry(0.86, 0.024, 0.86, 3, 0.01);
  const seamGeometry = new RoundedBoxGeometry(0.9, 0.012, 0.9, 3, 0.005);
  const plane = new THREE.PlaneGeometry(1, 1);
  geometries.push(bodyGeometry, capGeometry, seamGeometry, plane);
  const bodies = new THREE.InstancedMesh(bodyGeometry, bodyMaterial, COUNT);
  const caps = new THREE.InstancedMesh(capGeometry, capMaterial, COUNT);
  const seams = new THREE.InstancedMesh(seamGeometry, seamMaterial, COUNT);
  const instances: THREE.InstancedMesh[] = [bodies, caps, seams];
  scene.add(...instances);

  const agentMarks = AGENTS.map((agent, index) => {
    const bitmap = document.createElement("canvas");
    bitmap.width = bitmap.height = 256;
    const context = bitmap.getContext("2d");
    if (!context) throw new Error("Agent icon canvas is unavailable");
    const image = agentImages[index];
    const ratio = image.naturalWidth / image.naturalHeight;
    const iconSize = agent === "pi" ? 330 : 220;
    const width = iconSize * Math.min(1, ratio);
    const height = iconSize / Math.max(1, ratio);
    context.drawImage(image, (256 - width) / 2, (256 - height) / 2, width, height);
    if (agent !== "opencode") {
      context.globalCompositeOperation = "source-in";
      context.fillStyle = scenePalette.devboxMark;
      context.fillRect(0, 0, 256, 256);
    }
    const texture = new THREE.CanvasTexture(bitmap);
    texture.colorSpace = THREE.SRGBColorSpace;
    texture.anisotropy = renderer.capabilities.getMaxAnisotropy();
    textures.push(texture);
    const material = new THREE.MeshBasicMaterial({
      map: texture,
      transparent: true,
      depthWrite: false,
    });
    materials.push(material);
    const mesh = new THREE.InstancedMesh(
      plane,
      material,
      Math.ceil((COUNT - index) / AGENTS.length),
    );
    instances.push(mesh);
    scene.add(mesh);
    return { mesh, material };
  });

  const shellGeometry = new RoundedBoxGeometry(2.87, 2.87, 2.87, 5, 0.09);
  geometries.push(shellGeometry);
  const shellMaterial = surface(scenePalette.white);
  shellMaterial.transparent = true;
  const shell = new THREE.Mesh(shellGeometry, shellMaterial);
  scene.add(shell);
  const sharedTexture = new THREE.Texture(logoImage);
  sharedTexture.colorSpace = THREE.SRGBColorSpace;
  sharedTexture.needsUpdate = true;
  textures.push(sharedTexture);
  const sharedMaterial = new THREE.MeshBasicMaterial({
    map: sharedTexture,
    transparent: true,
    depthWrite: false,
  });
  materials.push(sharedMaterial);
  const sharedIcon = new THREE.Mesh(plane, sharedMaterial);
  sharedIcon.position.set(0, 0, 1.44);
  sharedIcon.scale.setScalar(2.15);
  shell.add(sharedIcon);

  const cubes = Array.from({ length: COUNT }, (_, index) => {
    const background = index >= ASSEMBLED_COUNT;
    const packed = new THREE.Vector3(
      (index % 3) - 1,
      (Math.floor(index / 3) % 3) - 1,
      Math.floor(index / 9) - 1,
    ).multiplyScalar(0.96);
    const size = (background ? 0.6 + (index % 4) * 0.1 : 0.65 + (index % 5) * 0.11) * 0.9;
    const rotation =
      index < 3
        ? foregroundRotations[index]
        : new THREE.Euler(
            Math.sin(index * 2.7) * 0.45,
            0.45 + Math.cos(index * 2.4) * 1.05,
            Math.sin(index * 1.7) * 0.4,
          );
    const shade = new THREE.Color().setScalar(background ? 0.65 : 1);
    bodies.setColorAt(index, shade);
    caps.setColorAt(index, shade);
    seams.setColorAt(index, shade);
    agentMarks[index % AGENTS.length].mesh.setColorAt(Math.floor(index / AGENTS.length), shade);
    return {
      packed,
      joined: packed.clone(),
      origin: packed.clone(),
      target: new THREE.Vector3(),
      size,
      rotation,
      orientation: new THREE.Euler(),
      fromRotation: new THREE.Euler(),
      background,
    };
  });
  const transform = new THREE.Object3D();
  const matrix = new THREE.Matrix4();
  const capTransform = new THREE.Matrix4().makeTranslation(0, 0.49, 0);
  const seamTransform = new THREE.Matrix4().makeTranslation(0, 0.475, 0);
  const iconTransform = new THREE.Matrix4().makeScale(0.7, 0.7, 0.7).setPosition(0, 0, 0.475);
  for (const mesh of instances) {
    mesh.instanceMatrix.setUsage(THREE.DynamicDrawUsage);
    // The instances move beyond their initial bounds during the split.
    mesh.frustumCulled = false;
  }

  const motion = window.matchMedia(REDUCED_MOTION_QUERY);
  let expansion = 0;
  let fromExpansion = 0;
  let targetExpansion = 0;
  let transitionElapsed = EXPANSION_DURATION;
  let transitionDuration = EXPANSION_DURATION;
  let entered = false;
  let previousVisibility = 0;
  let visible = false;
  let disposed = false;
  let lost = false;
  let animation = 0;
  let previousTime = 0;
  let ambientTime = 0;
  const joinRotation = new THREE.Euler();
  const joinFrequency = new THREE.Vector3();
  let joinDamping = 0.78;

  function draw() {
    const recombining =
      targetExpansion === 0 && fromExpansion > 0.04 && transitionElapsed < transitionDuration;
    const gather = easeOut(transitionElapsed / 400);
    const reveal = easeOut((transitionElapsed - 300) / 300);
    shell.rotation.set(
      recombining
        ? joinRotation.x *
            (1 - spring(Math.max(0, transitionElapsed - 340) / 1000, joinDamping, joinFrequency.x))
        : 0,
      recombining
        ? joinRotation.y *
            (1 - spring(Math.max(0, transitionElapsed - 375) / 1000, joinDamping, joinFrequency.y))
        : 0,
      recombining
        ? joinRotation.z *
            (1 - spring(Math.max(0, transitionElapsed - 320) / 1000, joinDamping, joinFrequency.z))
        : 0,
    );
    shell.scale.setScalar(recombining ? reveal : 1);
    shellMaterial.opacity = recombining ? 1 : 1 - ease(expansion / 0.15);
    sharedMaterial.opacity = shellMaterial.opacity;
    shell.visible = shellMaterial.opacity > 0 && (!recombining || reveal > 0);
    for (const mesh of instances)
      mesh.visible = recombining ? transitionElapsed < 400 : expansion > 0.04;
    for (const mark of agentMarks)
      mark.material.opacity = recombining
        ? ease((fromExpansion - 0.15) / 0.55) * (1 - ease((transitionElapsed - 160) / 200))
        : ease((expansion - 0.15) / 0.55);
    const drift = motion.matches ? 0 : ease(expansion);
    cubes.forEach((cube, index) => {
      const rotationProgress =
        motion.matches || transitionElapsed >= transitionDuration
          ? 1
          : targetExpansion === 0
            ? ease(transitionElapsed / 400)
            : spring(
                Math.max(0, transitionElapsed - ((index * 47) % 130)) / 1000,
                0.5 + (index % 5) * 0.035,
                12 + ((index * 7) % 9),
              );
      cube.orientation.set(
        THREE.MathUtils.lerp(
          cube.fromRotation.x,
          recombining ? joinRotation.x : cube.rotation.x * targetExpansion,
          rotationProgress,
        ),
        THREE.MathUtils.lerp(
          cube.fromRotation.y,
          recombining ? joinRotation.y : cube.rotation.y * targetExpansion,
          rotationProgress,
        ),
        THREE.MathUtils.lerp(
          cube.fromRotation.z,
          recombining ? joinRotation.z : cube.rotation.z * targetExpansion,
          rotationProgress,
        ),
      );
      const phase = ambientTime * (0.65 + (index % 5) * 0.08) + index * 2.39996;
      transform.position.lerpVectors(cube.origin, cube.target, expansion);
      if (recombining && !cube.background)
        transform.position
          .addScaledVector(cube.joined, gather)
          .addScaledVector(cube.packed, -gather);
      transform.position
        .addScaledVector(right, Math.sin(phase * 0.83) * 0.035 * drift)
        .addScaledVector(up, Math.cos(phase) * 0.065 * drift);
      transform.rotation.set(
        cube.orientation.x + Math.sin(phase) * 0.018 * drift,
        cube.orientation.y + Math.sin(phase * 0.7) * 0.025 * drift,
        cube.orientation.z + Math.cos(phase * 0.9) * 0.012 * drift,
      );
      const size = cube.background
        ? cube.size * ease(((recombining ? fromExpansion : expansion) - 0.08) / 0.92)
        : THREE.MathUtils.lerp(1, cube.size, recombining ? fromExpansion : expansion);
      transform.scale.setScalar(
        recombining
          ? cube.background
            ? size * (1 - easeOut(transitionElapsed / 200))
            : THREE.MathUtils.lerp(size, 0.55, easeOut(transitionElapsed / 160))
          : size,
      );
      transform.updateMatrix();
      bodies.setMatrixAt(index, transform.matrix);
      matrix.multiplyMatrices(transform.matrix, capTransform);
      caps.setMatrixAt(index, matrix);
      matrix.multiplyMatrices(transform.matrix, seamTransform);
      seams.setMatrixAt(index, matrix);
      matrix.multiplyMatrices(transform.matrix, iconTransform);
      agentMarks[index % AGENTS.length].mesh.setMatrixAt(Math.floor(index / AGENTS.length), matrix);
    });
    for (const mesh of instances) mesh.instanceMatrix.needsUpdate = true;
    focusEffect.render(scene, shell.position, ease(expansion));
  }
  function tick(now: number) {
    animation = 0;
    if (disposed || lost || !visible) return;
    const delta = previousTime ? Math.min(now - previousTime, 100) : 0;
    previousTime = now;
    if (!motion.matches) ambientTime += delta / 1000;
    transitionElapsed = Math.min(transitionDuration, transitionElapsed + delta);
    const progress =
      targetExpansion === 0
        ? easeOut(transitionElapsed / 400)
        : transitionElapsed >= EXPANSION_DURATION
          ? 1
          : spring((Math.max(0, transitionElapsed) / 1000) * (500 / EXPANSION_DURATION));
    expansion = THREE.MathUtils.lerp(fromExpansion, targetExpansion, progress);
    draw();
    if (!motion.matches && (targetExpansion === 1 || transitionElapsed < transitionDuration))
      animation = requestAnimationFrame(tick);
  }
  function requestDraw() {
    if (disposed || lost || animation || !visible) return;
    previousTime = 0;
    animation = requestAnimationFrame(tick);
  }
  function syncMotion() {
    cancelAnimationFrame(animation);
    animation = 0;
    if (motion.matches) {
      expansion = targetExpansion;
      transitionElapsed = transitionDuration;
    }
    requestDraw();
  }
  function resize() {
    if (disposed || lost) return;
    const { width, height } = stage.getBoundingClientRect();
    if (!width || !height) return;
    camera.aspect = width / height;
    const distance = Math.max(13.5, 16.8 / camera.aspect);
    camera.position.copy(cameraDirection).multiplyScalar(distance);
    camera.updateProjectionMatrix();
    const mobile = width < 1024;
    const centerY = mobile ? -0.57 : 0;
    const halfHeight = Math.tan(THREE.MathUtils.degToRad(camera.fov / 2)) * distance;
    const halfWidth = halfHeight * camera.aspect;
    const focus = right
      .clone()
      .multiplyScalar(mobile ? 0 : -halfWidth * 0.46)
      .addScaledVector(up, halfHeight * centerY);
    shell.position.copy(focus);
    cubes.forEach((cube, index) => {
      let x: number;
      let y: number;
      if (cube.background) {
        const slot = index - ASSEMBLED_COUNT;
        x = ((slot % 6) - 2.5) * 0.43 + Math.sin(index * 3.1) * 0.13;
        y = (Math.floor(slot / 6) - 2.5) * 0.38 + Math.cos(index * 1.7) * 0.1;
      } else if (index < 3) {
        x = mobile ? [0, -0.5, 0.48][index] : [-0.48, -0.68, -0.24][index];
        y = mobile ? [-0.34, -0.68, -0.73][index] : [0.27, -0.27, -0.34][index];
      } else {
        const slot = index - 3 >= 12 ? index - 2 : index - 3;
        x = ((slot % 5) - 2) * 0.51 + Math.sin(index * 4.7) * 0.09;
        y = (Math.floor(slot / 5) - 2) * 0.49 + Math.cos(index * 2.3) * 0.08;
      }
      x *= 0.84;
      y = THREE.MathUtils.lerp(centerY, y, 0.84);
      const depth = cube.background
        ? -4 - (index % 5) * 1.2
        : index < 3
          ? 1
          : -1 - (index % 4) * 0.8;
      const depthScale = (distance - depth) / distance;
      cube.origin.copy(cube.packed).add(focus);
      cube.target
        .copy(right)
        .multiplyScalar(x * halfWidth * depthScale)
        .addScaledVector(up, y * halfHeight * depthScale)
        .addScaledVector(cameraDirection, depth);
      if (cube.background) cube.origin.copy(cube.target);
      if (index < 3) cube.size = mobile ? 0.84 : 1.18;
    });
    renderer.setSize(width, height, false);
    focusEffect.resize(width, height);
    requestDraw();
  }
  function transitionTo(target: 0 | 1) {
    if (target === 0) {
      joinRotation.set(
        THREE.MathUtils.randFloatSpread(0.5),
        THREE.MathUtils.randFloat(0.35, 0.55) * (Math.random() < 0.5 ? -1 : 1),
        THREE.MathUtils.randFloatSpread(0.36),
      );
      joinFrequency.set(
        THREE.MathUtils.randFloat(14, 18),
        THREE.MathUtils.randFloat(13, 17),
        THREE.MathUtils.randFloat(15, 19),
      );
      joinDamping = THREE.MathUtils.randFloat(0.74, 0.82);
      for (const cube of cubes)
        cube.joined.copy(cube.packed).multiplyScalar(0.55).applyEuler(joinRotation);
    }
    for (const cube of cubes) cube.fromRotation.copy(cube.orientation);
    fromExpansion = expansion;
    targetExpansion = target;
    transitionDuration = targetExpansion === 1 ? ROTATION_SETTLE_DURATION : RECOMBINE_DURATION;
    transitionElapsed = motion.matches ? transitionDuration : 0;
    stage.setAttribute("aria-pressed", String(targetExpansion === 1));
    requestDraw();
  }
  function toggleExpansion() {
    transitionTo(targetExpansion === 1 ? 0 : 1);
  }
  function contextLost(event: Event) {
    event.preventDefault();
    lost = true;
    cancelAnimationFrame(animation);
    animation = 0;
    onContextLost();
  }
  const stopWatching = watchOnScreen(
    stage,
    (onScreen) => {
      visible = onScreen;
      syncMotion();
    },
    {
      threshold: [0, 0.2, 0.4, 0.5, 0.6, 0.7, 0.8, 0.85, 0.9, 1],
      onIntersect: (entry) => {
        const coverage =
          entry.intersectionRect.height /
          Math.min(entry.boundingClientRect.height, window.innerHeight);
        const arriving = coverage > previousVisibility;
        if (!entered && coverage >= 0.6 && arriving) {
          entered = true;
          transitionTo(1);
        } else if (entered && coverage <= 0.85 && !arriving) {
          entered = false;
          transitionTo(0);
        }
        previousVisibility = coverage;
        if (!entry.isIntersecting) {
          expansion = fromExpansion = targetExpansion = 0;
          transitionElapsed = transitionDuration;
          stage.setAttribute("aria-pressed", "false");
        }
      },
    },
  );
  const resizeObserver = new ResizeObserver(resize);
  resizeObserver.observe(stage);
  stage.setAttribute("aria-pressed", "false");
  stage.addEventListener("click", toggleExpansion);
  canvas.addEventListener("webglcontextlost", contextLost);
  motion.addEventListener("change", syncMotion);
  resize();

  return {
    dispose() {
      disposed = true;
      cancelAnimationFrame(animation);
      stopWatching();
      resizeObserver.disconnect();
      stage.removeEventListener("click", toggleExpansion);
      canvas.removeEventListener("webglcontextlost", contextLost);
      motion.removeEventListener("change", syncMotion);
      for (const mesh of instances) mesh.dispose();
      for (const geometry of geometries) geometry.dispose();
      for (const material of materials) material.dispose();
      for (const texture of textures) texture.dispose();
      environment.dispose();
      focusEffect.dispose();
      renderer.dispose();
    },
  };
}
