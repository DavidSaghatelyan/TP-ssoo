package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// --------------------------------------------------------------------------
// CONFIG
type Config struct {
	PortMemory     int    `json:"port_memory"`
	IpMemory       string `json:"ip_memory"`
	MemorySize     int    `json:"memory_size"`
	PageSize       int    `json:"page_size"`
	EntriesPerPage int    `json:"entries_per_page"`
	NumberOfLevels int    `json:"number_of_levels"`
	MemoryDelay    int    `json:"memory_delay"`
	SwapfilePath   string `json:"swapfile_path"`
	SwapDelay      int    `json:"swap_delay"`
	Log_level      string `json:"log_level"`
	DumpPath       string `json:"dump_path"`
	ScriptsPath    string `json:"scripts_path"`
}

func LoadConfig(path string) (Config, error) {
	var config Config
	file, err := os.Open(path)
	if err != nil {
		return config, err
	}
	defer file.Close()

	decoder := json.NewDecoder(file)
	err = decoder.Decode(&config)
	return config, err
}

var configMem Config
var InstruccionesPorProceso map[int][]string
var mu sync.Mutex

// --------------------------------------------------------------------------
// LOGGER
func getLogLevel(config Config) slog.Level {
	switch config.Log_level {
	case "TRACE":
		return LevelTrace
	case "DEBUG":
		return LevelDebug
	case "WARN":
		return LevelWarn
	case "ERROR":
		return LevelError
	default:
		return LevelInfo
	}
}

const (
	LevelTrace = slog.Level(-8)
	LevelDebug = slog.Level(-4)
	LevelWarn  = slog.Level(4)
	LevelError = slog.Level(8)
	LevelInfo  = slog.Level(0)
)

//------------------------------------------------------------------------------------------
// TYPES Y CONSTANTES NECESARIAS

// DEFINICIÓN DE MEMORIA
// Armo un array de bytes pero segmento la parte de usuario (el resto es para kernel)
type MemoriaFisica struct {
	Datos []byte /*
		InicioUsuario int
		FinUsuario    int*/
}

// Defino tamaño de espacio Kernel
const TamKernel = 1 * 1024 // 1 KB

// Memoria de Usuario
// ESQUEMA DE MEMORIA - DEFINICIÓN DE PAGINACIÓN JERÁRQUICA MULTINIVEL
type EntradaTabla struct {
	Presente bool
	Marco    int    // índice del marco en memoria física
	Subtabla *Tabla // para niveles intermedios
}

type Tabla struct {
	Entradas []*EntradaTabla
	Marco    uint32
}

type Proceso struct {
	PID       int
	TablaRaiz *Tabla
	PC        int // program counter lógico

	// Métricas por proceso
	AccesosTablaPag   int
	InstSolicitadas   int
	AccesosSwap       int
	AccesosMemoria    int
	LecturasMemoria   int
	EscriturasMemoria int
}

// Gestor de memoria
type GestorMemoria struct {
	Memoria             *MemoriaFisica
	Config              Config
	MarcosLibres        []bool
	SiguienteMarcoLibre int
	Procesos            map[int]*Proceso
	Mutex               sync.Mutex
	UsoSwap             map[int][]EntradaSwap
}

// ------------------------------------------------------------------------------------------
// FUNCIONES
// Creo la memoria como tal
func CrearMemoria(config Config) MemoriaFisica {
	datos := make([]byte, configMem.MemorySize)

	return MemoriaFisica{
		Datos: datos, /*
			InicioUsuario: TamKernel,
			FinUsuario:    config.MemorySize - 1,*/
	}
}

// MANEJO DE SWAP
type EntradaSwap struct {
	Pagina int   // número de página en swap
	Offset int64 // posición dentro del archivo swap
}

// Valido que la dirección apunte al espacio de usuario
func ValidarAcceso(dirFisica int, memoria MemoriaFisica) error {
	/*if dirFisica < memoria.InicioUsuario || dirFisica > memoria.FinUsuario {
		return errors.New("acceso no autorizado: fuera del espacio de usuario")
	}*/
	return nil
}

// Crear una tabla vacía
func CrearTabla(config Config, nivel int) *Tabla {
	tabla := &Tabla{
		Entradas: make([]*EntradaTabla, config.EntriesPerPage),
	}

	// Si no es el último nivel, se crean subtablas
	if nivel < config.NumberOfLevels-1 {
		for i := 0; i < config.EntriesPerPage; i++ {
			tabla.Entradas[i] = &EntradaTabla{
				Presente: true,
				Subtabla: CrearTabla(config, nivel+1),
			}
		}
	}

	return tabla
}

// Función para traducir una dirección lógica en dirección física
func TraducirDireccionLogica(dir uint32, tablaRaiz *Tabla, config Config) (int, error) {
	bitsPorNivel := int(math.Log2(float64(config.EntriesPerPage)))
	bitsOffset := int(math.Log2(float64(config.PageSize)))

	// total de bits utilizados para niveles
	totalBitsNiveles := config.NumberOfLevels * bitsPorNivel

	if totalBitsNiveles+bitsOffset > 32 {
		return -1, errors.New("configuración inválida: demasiados niveles o entradas")
	}

	indice := tablaRaiz
	for nivel := 0; nivel < config.NumberOfLevels; nivel++ {
		// Desplazamiento desde la izquierda para este nivel
		shift := bitsOffset + bitsPorNivel*(config.NumberOfLevels-nivel-1)
		idx := int((dir >> shift) & ((1 << bitsPorNivel) - 1))

		if idx >= len(indice.Entradas) {
			return -1, fmt.Errorf("índice fuera de rango en nivel %d", nivel)
		}

		entry := indice.Entradas[idx]
		if nivel == config.NumberOfLevels-1 {
			// Último nivel, debe tener marco asignado
			if !entry.Presente {
				return -1, fmt.Errorf("página no presente (nivel %d, idx %d)", nivel, idx)
			}
			offset := int(dir & uint32(config.PageSize-1))
			return entry.Marco*config.PageSize + offset, nil
		}

		// Nivel intermedio: bajamos a la subtabla
		if entry.Subtabla == nil {
			return -1, fmt.Errorf("subtabla ausente en nivel %d, idx %d", nivel, idx)
		}
		indice = entry.Subtabla
	}

	return -1, errors.New("fallo inesperado en la traducción")
}

// Función para buscar el siguiente marco disponible
func (gm *GestorMemoria) BuscarProximoMarcoLibre() (int, error) {
	mu.Lock()
	defer mu.Unlock()

	for i := 0; i < len(gm.MarcosLibres); i++ {
		if !gm.MarcosLibres[i] {
			gm.MarcosLibres[i] = true // marcar como ocupado
			return i, nil
		}
	}
	return -1, fmt.Errorf("no hay marcos libres disponibles")
}

func (gm *GestorMemoria) cantidadMarcosLibres() int {
	libres := 0
	for _, ocupado := range gm.MarcosLibres {
		if !ocupado {
			libres++
		}
	}
	return libres
}

// GESTIÓN DE MEMORIA
func (gm *GestorMemoria) asignarPagina(tabla *Tabla, paginaLogica int, marco int) error {
	bits := int(math.Log2(float64(gm.Config.EntriesPerPage)))
	indices := make([]int, gm.Config.NumberOfLevels)
	for i := gm.Config.NumberOfLevels - 1; i >= 0; i-- {
		indices[i] = paginaLogica & ((1 << bits) - 1)
		paginaLogica >>= bits
	}

	actual := tabla
	for nivel := 0; nivel < gm.Config.NumberOfLevels; nivel++ {
		idx := indices[nivel]
		if nivel == gm.Config.NumberOfLevels-1 {
			actual.Entradas[idx] = &EntradaTabla{
				Presente: true,
				Marco:    marco,
			}
		} else {
			if actual.Entradas[idx].Subtabla == nil {
				actual.Entradas[idx].Subtabla = CrearTabla(gm.Config, nivel+1)
				actual.Entradas[idx].Presente = true
			}
			actual = actual.Entradas[idx].Subtabla
		}
	}
	return nil
}

// Función para cargar un pseudocódigo en memoria
func (gm *GestorMemoria) CargarPseudocodigo(pid int, archivo_pseudocodigo string, proceso *Proceso) error {
	archivo_pseudocodigo = archivo_pseudocodigo + ".txt"
	archivo := filepath.Join("../utils/pseudocodigos/", archivo_pseudocodigo)

	slog.Info("Cargando pseudocódigo", "PID", pid, "Archivo", archivo)

	file, err := os.Open(archivo)
	if err != nil {
		slog.Error("Error al abrir archivo de pseudocódigo", "PID", pid, "Archivo", archivo, "error", err)
		return fmt.Errorf("error al abrir el script: %w", err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	indice := 0
	totalBytes := 0

	InstruccionesPorProceso[pid] = make([]string, 0)

	for scanner.Scan() {
		instruccion := scanner.Text()
		instruccionCopia := string(instruccion) // crear una copia para tener dirección válida

		InstruccionesPorProceso[pid] = append(InstruccionesPorProceso[pid], instruccionCopia)

		slog.Info("Instrucción cargada", "PID", pid, "Índice", indice, "Texto", instruccion)
		totalBytes += len(instruccion)
		indice++

		/*
				CODIGO LUCIO
				InstruccionesPorProceso[pid][indice] = append(dispositivosIO[data.Name], &DispositivoIO{
				Name:  data.Name,
				Ip:    data.Ip_io,
				Port:  data.Port_io,
				State: "DISPONIBLE",
				Pid:   0,
			})

				slog.Info("marco", "SiguienteMarcoLibre", gm.SiguienteMarcoLibre)
				if gm.SiguienteMarcoLibre*gm.Config.PageSize >= gm.Config.MemorySize {
					return fmt.Errorf("memoria llena, no se puede cargar más instrucciones")
				}

				// Guardar instrucción en memoria (como string convertido a []byte)
				instruccion := scanner.Text()
				dir := gm.SiguienteMarcoLibre * gm.Config.PageSize
				copy(gm.Memoria.Datos[dir:], []byte(instruccion))

				// Asignar esa página en la tabla del proceso
				slog.Info("proceso tabla", "tabla", proceso.TablaRaiz, "indice", indice)
				if err := gm.asignarPagina(proceso.TablaRaiz, indice, gm.SiguienteMarcoLibre); err != nil {
					return err
				}

				gm.SiguienteMarcoLibre++
				totalBytes += len(instruccion)
				indice++*/

	}

	slog.Info("Pseudocódigo cargado", "PID", pid, "Instrucciones", indice)

	return scanner.Err()
}

// Función para inicializar un proceso
func (gm *GestorMemoria) InicializarProceso(pid int, script string, tamanio int) (*Proceso, error) {
	slog.Info("Inicializando proceso", "PID", pid, "Script", script, "Tamaño (bytes)", tamanio)
	proceso := &Proceso{
		PID:       pid,
		TablaRaiz: CrearTabla(gm.Config, 0),
		PC:        0,
	}

	err := gm.CargarPseudocodigo(pid, script, proceso)
	if err != nil {
		slog.Error("Error cargando pseudocódigo", "PID", pid, "error", err)
		return nil, fmt.Errorf("archivo no encontrado: %w", err)
	}

	//Acá habría que cargar el proceso en tabla, según el tamanño que llega desde la conexión con kernel.
	//Luego esa misma dirección es donde se lee y escribe, con la llegada de la petición de cpu

	cantPaginas := int(math.Ceil(float64(tamanio) / float64(gm.Config.PageSize)))
	marcosDisponibles := gm.cantidadMarcosLibres()
	if marcosDisponibles >= cantPaginas {
		slog.Info("Asignando páginas al proceso", "PID", pid, "Cantidad de páginas", cantPaginas)
		for i := 0; i < cantPaginas; i++ {
			gm.SiguienteMarcoLibre, err = gm.BuscarProximoMarcoLibre()
			if err != nil {
				slog.Error("Memoria llena al asignar página", "PID", pid, "Página", i)
				return nil, fmt.Errorf("memoria llena, no se puede asignar más páginas al proceso %d", pid)
			}

			err := gm.asignarPagina(proceso.TablaRaiz, i, gm.SiguienteMarcoLibre)
			if err != nil {
				slog.Error("Error asignando página", "PID", pid, "Página", i, "Marco", gm.SiguienteMarcoLibre, "error", err)
				return nil, fmt.Errorf("fallo asignando página %d: %w", i, err)
			}

		}
	} else {
		slog.Warn("No hay suficientes marcos disponibles para inicialziar el proceso")
		return nil, fmt.Errorf("No hay suficientes marcos disponibles para inicializar el proceso %d", pid)
	}

	gm.Procesos[pid] = proceso

	return proceso, nil
}

func (gm *GestorMemoria) LeerSiguienteInstruccion(proceso *Proceso, pc int) (string, error) {
	dirLogica := uint32(proceso.PC * gm.Config.PageSize)
	dirFisica, err := TraducirDireccionLogica(dirLogica, proceso.TablaRaiz, gm.Config)
	if err != nil {
		return "", fmt.Errorf("fallo en traducción de PC=%d: %w", proceso.PC, err)
	}
	if err := ValidarAcceso(dirFisica, *gm.Memoria); err != nil {
		return "", err
	}

	time.Sleep(time.Duration(gm.Config.MemoryDelay) * time.Millisecond)

	// Leer hasta fin de instrucción (\n o fin de página)
	inicio := dirFisica
	fin := dirFisica + gm.Config.PageSize
	if fin > len(gm.Memoria.Datos) {
		fin = len(gm.Memoria.Datos)
	}
	instruccion := string(gm.Memoria.Datos[inicio:fin])
	// Cortar en primer \0 o \n
	for i, b := range instruccion {
		if b == 0 || b == '\n' {
			instruccion = instruccion[:i]
			break
		}
	}
	proceso.AccesosMemoria++
	proceso.LecturasMemoria++
	proceso.PC++ // avanzar el contador lógico
	proceso.InstSolicitadas++

	// Log obligatorio
	log.Printf("## PID: %d - Obtener instrucción: %d - Instrucción: %s", proceso.PID, proceso.PC, instruccion)
	slog.Info(fmt.Sprintf("## PID: %d - Obtener instrucción: %d - Instrucción: %s", proceso.PID, proceso.PC, instruccion))
	return instruccion, nil
}

func (gm *GestorMemoria) SuspenderProceso(pid int) (string, error) {
	gm.Mutex.Lock()
	defer gm.Mutex.Unlock()

	proceso, ok := gm.Procesos[pid]
	if !ok {
		return "", fmt.Errorf("proceso %d no encontrado", pid)
	}
	slog.Info(fmt.Sprintf("## %d Entre al suspender ", pid))
	//marcos := gm.obtenerMarcosProceso(proceso.TablaRaiz)
	marcos := ObtenerMarcosAsignados(proceso.TablaRaiz, 1, gm.Config.NumberOfLevels)
	*/if len(marcos) == 0 {
		return "", fmt.Errorf("el proceso %d no tiene marcos asignados", pid)
	}
	*/
	// Abrir swapfile en modo lectura/escritura, sin truncar
	file, err := os.OpenFile(gm.Config.SwapfilePath, os.O_CREATE|os.O_RDWR, 0666)
	if err != nil {
		return "", fmt.Errorf("no se pudo abrir archivo swap: %w", err)
	}
	defer file.Close()

	pageSize := gm.Config.PageSize
	offsetBase := int64(pid) * 10000

	var entradasSwap []EntradaSwap

	for i, marco := range marcos {
		inicio := marco * gm.Config.PageSize
		fin := inicio + gm.Config.PageSize
		if fin > len(gm.Memoria.Datos) {
			fin = len(gm.Memoria.Datos)
		}

		offset := offsetBase + int64(i*pageSize)
		contenido := gm.Memoria.Datos[inicio:fin]

		// Escribir en archivo en esa posición
		if _, err := file.WriteAt(contenido, offset); err != nil {
			return "", fmt.Errorf("error al escribir en swap: %w", err)
		}

		// Guardar entrada de swap
		entradasSwap = append(entradasSwap, EntradaSwap{
			Pagina: i,
			Offset: offset,
		})

		// Limpiar memoria física
		for j := inicio; j < fin; j++ {
			gm.Memoria.Datos[j] = 0
		}
	}
	// Guardar las entradas en el mapa global
	gm.UsoSwap[pid] = entradasSwap

	// Liberar marcos utilizados
	gm.LiberarMarcosDeProceso(pid, gm.Config.NumberOfLevels)

	slog.Info("Proceso suspendido ", "PID", pid)
	proceso.AccesosSwap++

	return "OK", nil
}

// Función desSuspenderProceso. Trae la info del proceso del swap a la memoria.
func (gm *GestorMemoria) DesSuspenderProceso(pid int) (string, error) {
	gm.Mutex.Lock()
	defer gm.Mutex.Unlock()
	slog.Info(fmt.Sprintf("## %d Entre al dessuspender ", pid))
	procesoAnterior, ok := gm.Procesos[pid]
	if !ok {
		return "", fmt.Errorf("el proceso con PID %d no existe", pid)
	}

	// 1. Liberar marcos previamente asignados
	gm.LiberarMarcosDeProceso(pid, gm.Config.NumberOfLevels)
	slog.Info("Liberar marcos ok")
	// 2. Crear nuevo proceso con nueva tabla
	proceso := &Proceso{
		PID:       pid,
		TablaRaiz: CrearTabla(gm.Config, 0),
		PC:        procesoAnterior.PC,
	}
	// 3. Restaurar desde SWAP
	swapFile, err := os.OpenFile(gm.Config.SwapfilePath, os.O_CREATE|os.O_RDWR, 0666)
	//swapFile, err := os.Open(gm.Config.SwapfilePath)
	if err != nil {
		return "", fmt.Errorf("no se pudo abrir el archivo de swap: %w", err)
	}
	defer swapFile.Close()
	slog.Info("Abrir de swap ok")
	entradasSwap, ok := gm.UsoSwap[pid]
	if !ok {
		return "", fmt.Errorf("no hay entradas de swap para PID %d", pid)
	}
	slog.Info("Hay entradas para PID")
	tamPagina := gm.Config.PageSize
	buffer := make([]byte, tamPagina)
	slog.Info("Restaurar de swap ok")
	for _, entrada := range entradasSwap {
		// Leer la página desde offset en archivo swap
		_, err := swapFile.ReadAt(buffer, entrada.Offset)
		if err != nil {
			return "", fmt.Errorf("error leyendo desde SWAP: %w", err)
		}
		// Buscar marco libre
		marco, err := gm.BuscarProximoMarcoLibre()
		if err != nil {
			return "", fmt.Errorf("no hay marcos libres para restaurar proceso %d", pid)
		}
		// Copiar datos a memoria principal
		dest := marco * tamPagina
		copy(gm.Memoria.Datos[dest:dest+tamPagina], buffer)

		// Asignar en tabla de páginas
		err = gm.asignarPagina(proceso.TablaRaiz, entrada.Pagina, marco)
		if err != nil {
			return "", fmt.Errorf("error en asignarPagina: %w", err)
		}
		// // Métrica
		// if m, ok := gm.Procesos[pid].AccesosMemoria; ok {
		// 	m.SubidasAMemoria++
		// }
	}
	// 4. Liberar las entradas de swap para este proceso
	slog.Info("Salir del for")
	delete(gm.UsoSwap, pid)

	// 5. Actualizar mapa de procesos
	gm.Procesos[pid] = proceso

	slog.Info("Proceso dessuspendido", "PID", pid)
	return "OK", nil
}

func (gm *GestorMemoria) LiberarMarcosDeProceso(pid int, niveles int) {
	proceso, ok := gm.Procesos[pid]
	if !ok || proceso.TablaRaiz == nil {
		return
	}

	// Obtener todos los marcos asignados recorriendo las tablas de páginas
	marcos := ObtenerMarcosAsignados(proceso.TablaRaiz, 1, niveles)

	for _, marco := range marcos {
		gm.LiberarMarco(marco)
	}
}

func ObtenerMarcosAsignados(tabla *Tabla, nivelActual, nivelMax int) []int {
	var marcos []int

	for _, entrada := range tabla.Entradas {
		if entrada == nil || !entrada.Presente {
			continue
		}

		if nivelActual == nivelMax {
			marcos = append(marcos, entrada.Marco)
		} else if entrada.Subtabla != nil {
			subMarcos := ObtenerMarcosAsignados(entrada.Subtabla, nivelActual+1, nivelMax)
			marcos = append(marcos, subMarcos...)
		}
	}

	return marcos
}

func (gm *GestorMemoria) LiberarMarco(marco int) {
	if marco >= 0 && marco < len(gm.MarcosLibres) {
		gm.MarcosLibres[marco] = false
	}
}

// Función finalizar Proceso. Libera marcos y elimina swap del proceso finalizado.
func (gm *GestorMemoria) FinalizarProceso(pid int) (string, error) {
	gm.Mutex.Lock()
	defer gm.Mutex.Unlock()

	proceso, ok := gm.Procesos[pid]
	if !ok {
		return "", fmt.Errorf("proceso %d no existe", pid)
	}

	slog.Info("Proceso destruido",
		"PID", pid,
		"Acc.T.Pag", proceso.AccesosTablaPag,
		"Inst.Sol.", proceso.InstSolicitadas,
		"SWAP", proceso.AccesosSwap,
		"Mem.Prin.", proceso.AccesosMemoria,
		"Lec.Mem.", proceso.LecturasMemoria,
		"Esc.Mem.", proceso.EscriturasMemoria,
	)
	// Log con métricas
	log.Printf("## PID: %d - Proceso Destruido - Métricas - Acc.T.Pag: %d; Inst.Sol.: %d; SWAP: %d; Mem.Prin.: %d; Lec.Mem.: %d; Esc.Mem.: %d",
		pid,
		proceso.AccesosTablaPag,
		proceso.InstSolicitadas,
		proceso.AccesosSwap,
		proceso.AccesosMemoria,
		proceso.LecturasMemoria,
		proceso.EscriturasMemoria,
	)

	// Liberar marcos usados: recorremos las tablas y marcamos los marcos como libres
	//liberados := gm.liberarMarcos(proceso.TablaRaiz)
	gm.LiberarMarcosDeProceso(proceso.PID, gm.Config.NumberOfLevels)
	delete(gm.Procesos, pid)
	slog.Info("Libere los marcos", "Cantidad libres", gm.cantidadMarcosLibres())

	// Eliminar archivo swap si existe
	swapFile := filepath.Join(gm.Config.SwapfilePath, fmt.Sprintf("%d.swap", pid))
	if err := os.Remove(swapFile); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("error al eliminar archivo swap: %w", err)
	}
	slog.Info("Libere los el swapp")
	proceso.AccesosSwap++
	return fmt.Sprintf("OK (marcos liberados)"), nil
}

func (gm *GestorMemoria) liberarMarcos(tabla *Tabla) int {
	count := 0
	for _, entrada := range tabla.Entradas {
		if entrada.Presente {
			if entrada.Subtabla != nil {
				count += gm.liberarMarcos(entrada.Subtabla)
			} else {
				// sobrescribimos con 0s (opcional)
				direccion := entrada.Marco * gm.Config.PageSize
				for i := 0; i < gm.Config.PageSize; i++ {
					gm.Memoria.Datos[direccion+i] = 0
				}
				count++
			}
		}
	}
	return count
}

func (gm *GestorMemoria) AccederTablaDePaginas(pid int, dirLogica uint32) (int, error) {
	gm.Mutex.Lock()
	defer gm.Mutex.Unlock()

	proceso, ok := gm.Procesos[pid]
	if !ok {
		return -1, fmt.Errorf("proceso %d no encontrado", pid)
	}
	proceso.AccesosTablaPag++

	tabla := proceso.TablaRaiz
	config := gm.Config
	bitsPorNivel := int(math.Log2(float64(config.EntriesPerPage)))
	bitsOffset := int(math.Log2(float64(config.PageSize)))

	for nivel := 0; nivel < config.NumberOfLevels; nivel++ {
		time.Sleep(time.Duration(config.MemoryDelay) * time.Millisecond) // retardo por nivel

		shift := bitsOffset + bitsPorNivel*(config.NumberOfLevels-nivel-1)
		idx := int((dirLogica >> shift) & ((1 << bitsPorNivel) - 1))

		if idx >= len(tabla.Entradas) {
			return -1, fmt.Errorf("índice fuera de rango en nivel %d", nivel)
		}

		entrada := tabla.Entradas[idx]

		if nivel == config.NumberOfLevels-1 {
			if !entrada.Presente {
				return -1, fmt.Errorf("página no presente en nivel final (idx %d)", idx)
			}
			return entrada.Marco, nil
		}

		if entrada.Subtabla == nil {
			return -1, fmt.Errorf("subtabla ausente en nivel %d", nivel)
		}

		tabla = entrada.Subtabla
	}

	return -1, errors.New("fallo inesperado accediendo tabla de páginas")
}

// Leer en la memoria
func (gm *GestorMemoria) LeerUsuario(pid int, dirLogica uint32) (byte, error) {
	gm.Mutex.Lock()
	defer gm.Mutex.Unlock()

	proceso, ok := gm.Procesos[pid]
	if !ok {
		return 0, fmt.Errorf("proceso %d no existe", pid)
	}

	dirFisica, err := TraducirDireccionLogica(dirLogica, proceso.TablaRaiz, gm.Config)
	// dirFisica, err := TraducirDireccionLogica(dirLogica, gm.Config)
	if err != nil {
		return 0, fmt.Errorf("traducción fallida: %w", err)
	}

	if err := ValidarAcceso(dirFisica, *gm.Memoria); err != nil {
		return 0, err
	}

	time.Sleep(time.Duration(gm.Config.MemoryDelay) * time.Millisecond)
	proceso.AccesosMemoria++
	proceso.LecturasMemoria++
	log.Printf("Lectura - Dir. Física: %d - Tamaño: %d", dirFisica, 1)

	return gm.Memoria.Datos[dirFisica], nil
}

// Escribir en la memoria
func (gm *GestorMemoria) EscribirUsuario(pid int, dirLogica uint32, valor byte) error {
	gm.Mutex.Lock()
	defer gm.Mutex.Unlock()

	proceso, ok := gm.Procesos[pid]
	if !ok {
		return fmt.Errorf("proceso %d no existe", pid)
	}

	dirFisica, err := TraducirDireccionLogica(dirLogica, proceso.TablaRaiz, gm.Config)
	if err != nil {
		return fmt.Errorf("traducción fallida: %w", err)
	}

	if err := ValidarAcceso(dirFisica, *gm.Memoria); err != nil {
		return err
	}

	time.Sleep(time.Duration(gm.Config.MemoryDelay) * time.Millisecond)

	log.Printf("## PID: %d - Escritura - Dir. Física: %d - Tamaño: %d", pid, dirFisica, 1)

	proceso.AccesosMemoria++
	proceso.EscriturasMemoria++

	gm.Memoria.Datos[dirFisica] = valor

	// Marcar el marco como ocupado
	nroMarco := dirFisica / gm.Config.PageSize
	if nroMarco >= 0 && nroMarco < len(gm.MarcosLibres) {
		gm.MarcosLibres[nroMarco] = true
	}
	return nil
}

func (gm *GestorMemoria) LeerPaginaCompleta(dirFisica int) ([]byte, error) {
	gm.Mutex.Lock()
	defer gm.Mutex.Unlock()

	slog.Info("Validando Acceso")
	if err := ValidarAcceso(dirFisica, *gm.Memoria); err != nil {
		return nil, err
	}

	if dirFisica%gm.Config.PageSize != 0 {
		slog.Info("La dirección no es el inicio de una página")
		return nil, fmt.Errorf("la dirección %d no es el inicio de una página", dirFisica)
	}

	time.Sleep(time.Duration(gm.Config.MemoryDelay) * time.Millisecond)

	fin := dirFisica + gm.Config.PageSize
	if fin > len(gm.Memoria.Datos) {
		fin = len(gm.Memoria.Datos)
	}

	// Devolver copia para evitar problemas con acceso concurrente
	contenido := make([]byte, fin-dirFisica)
	copy(contenido, gm.Memoria.Datos[dirFisica:fin])

	slog.Info("Lectura - Dir. Física: %d - Tamaño: %d", dirFisica, gm.Config.PageSize)

	return contenido, nil
}

func (gm *GestorMemoria) ActualizarPaginaCompleta(dirFisica int, datos []byte) error {
	gm.Mutex.Lock()
	defer gm.Mutex.Unlock()

	if err := ValidarAcceso(dirFisica, *gm.Memoria); err != nil {
		return err
	}

	if dirFisica%gm.Config.PageSize != 0 {
		return fmt.Errorf("la dirección %d no es el inicio de una página", dirFisica)
	}

	if len(datos) > gm.Config.PageSize {
		return fmt.Errorf("el tamaño de los datos excede el tamaño de página")
	}

	time.Sleep(time.Duration(gm.Config.MemoryDelay) * time.Millisecond)

	copy(gm.Memoria.Datos[dirFisica:dirFisica+len(datos)], datos)

	log.Printf("Escritura - Dir. Física: %d - Tamaño: %d", dirFisica, len(datos))

	return nil
}

// Generar dump con toda la info en memoria del proceso
func (gm *GestorMemoria) MemoryDump(pid int) error {
	gm.Mutex.Lock()
	defer gm.Mutex.Unlock()

	proceso, ok := gm.Procesos[pid]
	if !ok {
		return fmt.Errorf("proceso %d no existe", pid)
	}

	log.Printf("## PID: %d - Memory Dump solicitado", pid)

	// Obtener marcos usados
	//marcos := gm.obtenerMarcosProceso(proceso.TablaRaiz)
	marcos := ObtenerMarcosAsignados(proceso.TablaRaiz, 1, gm.Config.NumberOfLevels)
	if len(marcos) == 0 {
		return fmt.Errorf("el proceso %d no tiene marcos asignados", pid)
	}
	slog.Info("Obtuve los marcos")
	timestamp := time.Now().Format("20060102_150405")
	filename := fmt.Sprintf("%d-%s.dmp", pid, timestamp)
	filepath := filepath.Join(gm.Config.DumpPath, filename)

	file, err := os.Create(filepath)
	if err != nil {
		return fmt.Errorf("error al crear archivo dump: %w", err)
	}
	defer file.Close()

	for _, marco := range marcos {
		inicio := marco * gm.Config.PageSize
		fin := inicio + gm.Config.PageSize
		if fin > len(gm.Memoria.Datos) {
			fin = len(gm.Memoria.Datos)
		}
		_, err := file.Write(gm.Memoria.Datos[inicio:fin])
		if err != nil {
			return fmt.Errorf("error al escribir en archivo dump: %w", err)
		}
	}

	return nil
}

func (gm *GestorMemoria) obtenerMarcosProceso(tabla *Tabla) []int {
	var marcos []int
	for _, entrada := range tabla.Entradas {
		slog.Info("entre al for")
		slog.Info("valor presente", "valor", entrada.Presente)
		if entrada == nil || !entrada.Presente {
			slog.Info("entro al continue")
			continue
		}
		if entrada.Subtabla != nil {
			slog.Info("pre append subtabla")
			marcos = append(marcos, gm.obtenerMarcosProceso(entrada.Subtabla)...)
			slog.Info("hice append subtabla")
		} else {
			slog.Info("pre append tabla")
			marcos = append(marcos, entrada.Marco)
			slog.Info("hice append tabla")
		}
	}
	slog.Info("sali del for")
	return marcos
}

func (gm *GestorMemoria) BuscarMarcoAsignado(tabla *Tabla, nroPagina uint32) (int, error) {
	niveles := gm.Config.NumberOfLevels
	entradas := gm.Config.EntriesPerPage

	// bits usados por nivel
	bitsPorNivel := int(math.Log2(float64(entradas)))
	mascara := (1 << bitsPorNivel) - 1

	// calcular índices por nivel (del más alto al más bajo)
	indices := make([]uint32, niveles)
	for i := niveles - 1; i >= 0; i-- {
		indices[i] = nroPagina & uint32(mascara)
		nroPagina >>= bitsPorNivel
	}

	actual := tabla
	for nivel := 0; nivel < niveles; nivel++ {
		idx := indices[nivel]
		if int(idx) >= len(actual.Entradas) || actual.Entradas[idx] == nil || !actual.Entradas[idx].Presente {
			return -1, fmt.Errorf("entrada no presente en nivel %d, índice %d", nivel, idx)
		}

		if nivel == niveles-1 {
			return actual.Entradas[idx].Marco, nil
		}

		actual = actual.Entradas[idx].Subtabla
		if actual == nil {
			return -1, fmt.Errorf("subtabla nula en nivel %d", nivel)
		}
	}

	return -1, fmt.Errorf("no se encontró el marco")
}

// func (gm *GestorMemoria) BuscarEnTablas(tablaRaizmarco uint32, nroPagina uint32) (uint32, error) {
// 	niveles := gm.Config.NumberOfLevels
// 	entradas := gm.Config.EntriesPerPage

// 	// Calculamos el tamaño de índice por nivel
// 	bitsPorNivel := int(math.Log2(float64(entradas)))
// 	mascaraNivel := (1 << bitsPorNivel) - 1

// 	// Extraer índices por nivel (del más alto al más bajo)
// 	indices := make([]uint32, niveles)
// 	for i := niveles - 1; i >= 0; i-- {
// 		indices[i] = nroPagina & uint32(mascaraNivel)
// 		nroPagina >>= bitsPorNivel
// 	}

// 	// Simulación: navegar por las tablas en memoria
// 	marcoActual := tablaRaizmarco

// 	for nivel := 0; nivel < niveles; nivel++ {
// 		dirFisica := marcoActual*uint32(gm.Config.PageSize) + indices[nivel]*4

// 		// Simular retardo de acceso
// 		time.Sleep(time.Duration(gm.Config.MemoryDelay) * time.Millisecond)

// 		// Leer 4 bytes → próximo marco (usamos uint32)
// 		if int(dirFisica+4) > len(gm.Memoria.Datos) {
// 			return 0, fmt.Errorf("fuera de límites de memoria")
// 		}
// 		siguiente := binary.LittleEndian.Uint32(gm.Memoria.Datos[dirFisica : dirFisica+4])

// 		// log opcional de acceso por nivel
// 		log.Printf("Acceso tabla nivel %d, índice %d → marco %d", nivel, indices[nivel], siguiente)

// 		marcoActual = siguiente
// 	}

// 	return marcoActual, nil // marco de datos reales
// }

// DECLARACIÓN DE HANDLERS PARA ENDPOINTS
func manejarHTTP(gm *GestorMemoria) {

	http.HandleFunc("/cargar_proceso", gm.HandlerInicializar)
	http.HandleFunc("/instruccion", gm.HandlerLeerInstruccion)

	http.HandleFunc("/suspender", gm.HandlerSuspender)
	http.HandleFunc("/dessuspender", gm.HandlerDesSuspender)
	http.HandleFunc("/finalizar", gm.HandlerFinalizar)

	http.HandleFunc("/leer_tabla", gm.HandlerAccesoTabla)
	http.HandleFunc("/leer_memoria_usuario", gm.HandlerLeerUsuario)
	http.HandleFunc("/escribir_memoria_usuario", gm.HandlerEscribirUsuario)
	http.HandleFunc("/leer_pagina_completa", gm.HandlerLeerPagina)
	http.HandleFunc("/actualizar_pagina_completa", gm.HandlerActualizarPagina)

	http.HandleFunc("/obtener_marco", gm.HandlerObtenerMarco)
	http.HandleFunc("/tam_pagina", gm.HandlerTamPagina)

	http.HandleFunc("/dump_memory", gm.HandlerDump)

	fmt.Printf("Servidor HTTP de Memoria en puerto %d\n", gm.Config.PortMemory)
	http.ListenAndServe(":"+strconv.Itoa(gm.Config.PortMemory), nil)
}

func (gm *GestorMemoria) HandlerInicializar(w http.ResponseWriter, r *http.Request) {

	var req struct {
		PID                 int    `json:"pid"`
		Nombre_pseudocodigo string `json:"nombre_pseudocodigo"`
		Tamano              int    `json:"tamano"`
	}

	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&req); err != nil {
		http.Error(w, "JSON inválido", http.StatusBadRequest)
		return
	}
	slog.Info("Request recibido", "req", req)

	proceso, err := gm.InicializarProceso(req.PID, req.Nombre_pseudocodigo, req.Tamano)
	slog.Info("Inicializando proceso:", "PID", req.PID, "Archivo", req.Nombre_pseudocodigo)

	if err != nil {
		slog.Error("Error inicializando proceso", "error", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	data, err := json.Marshal(proceso)
	if err != nil {
		http.Error(w, "Error serializando proceso", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Write(data)

}

func (gm *GestorMemoria) HandlerLeerInstruccion(w http.ResponseWriter, r *http.Request) {
	pidStr := r.URL.Query().Get("pid")
	pidPC := r.URL.Query().Get("indice")
	pid, err := strconv.Atoi(pidStr)
	//slog.Info("Pedido de instrucción: ", "pid", pidStr, "PC", pidPC)

	if err != nil {
		http.Error(w, "PID inválido", http.StatusBadRequest)
		return
	}
	pc, err := strconv.Atoi(pidPC)
	if err != nil {
		http.Error(w, "PC inválido", http.StatusBadRequest)
		return
	}

	//logger.Info("Pedido de instrucción: ", "pid", pid, "PC", pc)
	/*proceso, ok := gm.Procesos[pid]
	if !ok {
		http.Error(w, "Proceso no encontrado", http.StatusNotFound)
		return
	}

	instruccion, err := gm.LeerSiguienteInstruccion(proceso, pc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}*/

	//instruccion := InstruccionesPorProceso[pid-1][pc]

	/*No estoy seguro pero me parece que es mejor que lo leamos directamente de memoria en vez de desde el map, por ej. en caso de que haya swap y no esten sincronizados.
	 */
	instrucciones, ok := InstruccionesPorProceso[pid]
	if !ok || pc >= len(instrucciones) {
		http.Error(w, "Instrucción no encontrada", http.StatusNotFound)
		return
	}

	instruccion := instrucciones[pc]

	slog.Info("Pedido de instrucción", "PID", pid, "PC", pc)
	/*
		proceso, ok := gm.Procesos[pid]
		if !ok {
			http.Error(w, "Proceso no encontrado", http.StatusNotFound)
			return
		}

		instruccion, err := gm.LeerSiguienteInstruccion(proceso, pc)
		if err != nil {
			slog.Error("Error leyendo instrucción", "PID", pid, "PC", pc, "error", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	*/
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"instruccion": instruccion,
	})
}

func (gm *GestorMemoria) HandlerSuspender(w http.ResponseWriter, r *http.Request) {
	pidStr := r.URL.Query().Get("pid")
	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		http.Error(w, "PID inválido", http.StatusBadRequest)
		return
	}

	resp, err := gm.SuspenderProceso(pid)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Write([]byte(resp))
}

func (gm *GestorMemoria) HandlerDesSuspender(w http.ResponseWriter, r *http.Request) {
	pidStr := r.URL.Query().Get("pid")
	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		http.Error(w, "PID inválido", http.StatusBadRequest)
		return
	}
	resp, err := gm.DesSuspenderProceso(pid)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Write([]byte(resp))
}

func (gm *GestorMemoria) HandlerFinalizar(w http.ResponseWriter, r *http.Request) {
	pidStr := r.URL.Query().Get("pid")
	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		http.Error(w, "PID inválido", http.StatusBadRequest)
		return
	}
	resp, err := gm.FinalizarProceso(pid)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Write([]byte(resp))
}

func (gm *GestorMemoria) HandlerAccesoTabla(w http.ResponseWriter, r *http.Request) {
	pidStr := r.URL.Query().Get("pid")
	dirStr := r.URL.Query().Get("direccion")

	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		http.Error(w, "PID inválido", http.StatusBadRequest)
		return
	}

	dir, err := strconv.ParseUint(dirStr, 10, 32)
	if err != nil {
		http.Error(w, "Dirección lógica inválida", http.StatusBadRequest)
		return
	}

	marco, err := gm.AccederTablaDePaginas(pid, uint32(dir))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Write([]byte(fmt.Sprintf("Marco: %d", marco)))
}

// Handler para leer en la memoria
func (gm *GestorMemoria) HandlerLeerUsuario(w http.ResponseWriter, r *http.Request) {
	pidStr := r.URL.Query().Get("pid")
	dirStr := r.URL.Query().Get("direccion")

	pid, _ := strconv.Atoi(pidStr)
	dir, _ := strconv.ParseUint(dirStr, 10, 32)

	valor, err := gm.LeerUsuario(pid, uint32(dir))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Write([]byte(fmt.Sprintf("%d", valor)))
}

// Handler para escribir en la memoria
func (gm *GestorMemoria) HandlerEscribirUsuario(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PID             int    `json:"pid"`
		DireccionFisica uint32 `json:"direccion_fisica"`
		Contenido       []byte `json:"contenido"` // asumimos que es una página completa
	}
	err := json.NewDecoder(r.Body).Decode(&req)
	slog.Info("Payload recibido de CPU", "PID", req.PID, "Direccion Fisica", req.DireccionFisica)
	if err != nil {
		http.Error(w, "JSON inválido: "+err.Error(), http.StatusBadRequest)
		return
	}

	if len(req.Contenido) != gm.Config.PageSize {
		http.Error(w, fmt.Sprintf("Tamaño de página incorrecto. Esperado: %d, recibido: %d",
			gm.Config.PageSize, len(req.Contenido)), http.StatusBadRequest)
		return
	}

	// Escribir la página completa en memoria física
	copy(gm.Memoria.Datos[req.DireccionFisica:], req.Contenido)

	// Marcar marcos como ocupados
	marco := req.DireccionFisica / uint32(gm.Config.PageSize)
	gm.Mutex.Lock()
	if int(marco) >= 0 && int(marco) < len(gm.MarcosLibres) {
		gm.MarcosLibres[marco] = true
	}

	gm.Mutex.Unlock()

	w.Write([]byte("OK"))
	// pidStr := r.URL.Query().Get("pid")
	// dirStr := r.URL.Query().Get("direccion")
	// valorStr := r.URL.Query().Get("valor")

	// pid, _ := strconv.Atoi(pidStr)
	// dir, _ := strconv.ParseUint(dirStr, 10, 32)
	// valor, _ := strconv.Atoi(valorStr)

	// err := gm.EscribirUsuario(pid, uint32(dir), byte(valor))
	// if err != nil {
	// 	http.Error(w, err.Error(), http.StatusInternalServerError)
	// 	return
	// }

	// w.Write([]byte("OK"))
}

// Handler para leer página completa
func (gm *GestorMemoria) HandlerLeerPagina(w http.ResponseWriter, r *http.Request) {
	dirStr := r.URL.Query().Get("direccion")
	slog.Info("Estoy en Leer Pagina Completa", "Direccion", dirStr)
	dir, err := strconv.Atoi(dirStr)
	if err != nil {
		http.Error(w, "Dirección inválida", http.StatusBadRequest)
		return
	}

	contenido, err := gm.LeerPaginaCompleta(dir)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Devolver como string con bytes hex o base64, o directamente como texto
	w.Write([]byte(string(contenido)))
}

// Handler para escribir página completa
func (gm *GestorMemoria) HandlerActualizarPagina(w http.ResponseWriter, r *http.Request) {
	dirStr := r.URL.Query().Get("direccion")
	dir, err := strconv.Atoi(dirStr)
	if err != nil {
		http.Error(w, "Dirección inválida", http.StatusBadRequest)
		return
	}

	datos, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "No se pudo leer el cuerpo", http.StatusBadRequest)
		return
	}
	defer r.Body.Close()

	err = gm.ActualizarPaginaCompleta(dir, datos)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Write([]byte("OK"))
}

// Handler para hacer dump del proceso
func (gm *GestorMemoria) HandlerDump(w http.ResponseWriter, r *http.Request) {
	pidStr := r.URL.Query().Get("pid")
	pid, err := strconv.Atoi(pidStr)
	if err != nil {
		http.Error(w, "PID inválido", http.StatusBadRequest)
		return
	}

	err = gm.MemoryDump(pid)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Write([]byte("OK"))
}

func (gm *GestorMemoria) HandlerTamPagina(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	respuesta := map[string]uint32{
		"tam_pagina": uint32(configMem.PageSize),
	}

	err := json.NewEncoder(w).Encode(respuesta)
	if err != nil {
		http.Error(w, "error generando respuesta JSON", http.StatusInternalServerError)
	}
}

func (gm *GestorMemoria) HandlerObtenerMarco(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PID    int    `json:"pid"`
		Pagina uint32 `json:"pagina"`
	}

	// Decodificar body
	err := json.NewDecoder(r.Body).Decode(&req)
	slog.Info("Recibi parametros de CPU", "PID", req.PID, "Pagina", req.Pagina)
	if err != nil {
		http.Error(w, "Error al decodificar request", http.StatusBadRequest)
		return
	}

	// Buscar proceso
	proceso, ok := gm.Procesos[req.PID]
	slog.Info("Proceso encontrado", "Proceso", proceso)
	if !ok {
		http.Error(w, "Proceso no encontrado", http.StatusNotFound)
		return
	}

	// Traducir página a marco
	// marco, err := gm.BuscarEnTablas(proceso.TablaRaiz.Marco, req.Pagina)
	// slog.Info("Traduccion Pagina a Marco", "Marco", marco)
	// if err != nil {
	// 	http.Error(w, fmt.Sprintf("Error al buscar marco: %v", err), http.StatusInternalServerError)
	// 	return
	// }

	marco, err := gm.BuscarMarcoAsignado(proceso.TablaRaiz, req.Pagina)
	if err != nil {
		log.Println("Error:", err)
	} else {
		log.Println("Marco asignado:", marco)
	}

	// Log de acceso a tabla de páginas
	proceso.AccesosTablaPag++
	log.Printf("## PID: %d - Acceso a Tabla de Páginas - Página: %d → Marco: %d", req.PID, req.Pagina, marco)

	// Responder
	resp := struct {
		Marco uint32 `json:"marco"`
	}{
		Marco: uint32(marco),
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// MAIN DEL MÓDULO MEMORIA
func main() {

	logFile, err := os.OpenFile("memoria.log", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666)
	if err != nil {
		panic("Cannot open log file: " + err.Error())
	}
	defer logFile.Close()

	// Crear un handler que escriba en el archivo
	handler := slog.NewTextHandler(logFile, &slog.HandlerOptions{
		Level: slog.LevelInfo, // Puedes cambiar a LevelDebug, etc.
	})
	// Establecer el logger por defecto con el handler creado
	logger := slog.New(handler)
	slog.SetDefault(logger)

	// Recibimos config
	conf, err := LoadConfig("config.json")
	if err != nil {
		slog.Error("Error loading config", "error", err)
		return
	}
	configMem = conf

	// Establecemos log level
	slog.SetLogLoggerLevel(getLogLevel(configMem))

	//CREAR MEMORIA
	memoria := CrearMemoria(configMem)
	InstruccionesPorProceso = make(map[int][]string)

	fmt.Printf("Memoria total: %d bytes\n", len(memoria.Datos))
	//fmt.Printf("Espacio de usuario: desde %d hasta %d\n", memoria.InicioUsuario, memoria.FinUsuario)
	cantMarcos := configMem.MemorySize / conf.PageSize
	gestor := GestorMemoria{
		Memoria:             &memoria,
		Config:              configMem,
		SiguienteMarcoLibre: 0,
		MarcosLibres:        make([]bool, cantMarcos),
		Procesos:            make(map[int]*Proceso),
		UsoSwap:             make(map[int][]EntradaSwap),
	}

	manejarHTTP(&gestor)
}
